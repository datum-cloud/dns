// SPDX-License-Identifier: AGPL-3.0-only

package runtime

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

func exportedExpiry(t *testing.T, path string) (float64, bool) {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "internal_dns_kubeconfig_certificate_expiration_timestamp_seconds" {
			continue
		}
		for _, metric := range family.GetMetric() {
			if len(metric.GetLabel()) == 1 && metric.GetLabel()[0].GetName() == "kubeconfig" && metric.GetLabel()[0].GetValue() == path {
				return metric.GetGauge().GetValue(), true
			}
		}
	}
	return 0, false
}

func expectExpiry(t *testing.T, path string, want time.Time) {
	t.Helper()
	got, ok := exportedExpiry(t, path)
	if !ok || got != float64(want.Unix()) {
		t.Fatalf("exported expiry %.0f, present %t; want %d", got, ok, want.Unix())
	}
}

func kubeconfigClient(t *testing.T, path string) kubernetes.Interface {
	t.Helper()
	config, err := restConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	c, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCertificateExpiryFollowsTheCertificateInUse(t *testing.T) {
	api := newCertificateAPI(t)
	volume := newKubeconfigVolume(t, api.Server)
	first, second := time.Now().Add(time.Hour), time.Now().Add(48*time.Hour)
	volume.write(t, "first", volume.kubeconfig(t, "first", first))
	api.accept("first")
	c := kubeconfigClient(t, volume.path())
	idle := kubeconfigClient(t, volume.path())
	expectExpiry(t, volume.path(), first)

	volume.write(t, "second", volume.kubeconfig(t, "second", second))
	expectExpiry(t, volume.path(), first)

	api.accept("second")
	eventuallyGet(t, c)
	expectExpiry(t, volume.path(), first)
	eventuallyGet(t, idle)
	expectExpiry(t, volume.path(), second)
}

func TestFailedReloadKeepsTheExpiryInUse(t *testing.T) {
	api := newCertificateAPI(t)
	volume := newKubeconfigVolume(t, api.Server)
	first, second := time.Now().Add(time.Hour), time.Now().Add(48*time.Hour)
	volume.write(t, "first", volume.kubeconfig(t, "first", first))
	api.accept("first")
	c := kubeconfigClient(t, volume.path())

	mismatched, err := clientcmd.Load(volume.kubeconfig(t, "mismatched", second))
	if err != nil {
		t.Fatal(err)
	}
	other, err := clientcmd.Load(volume.kubeconfig(t, "other", second))
	if err != nil {
		t.Fatal(err)
	}
	mismatched.AuthInfos["u"].ClientKeyData = other.AuthInfos["u"].ClientKeyData
	contents, err := clientcmd.Write(*mismatched)
	if err != nil {
		t.Fatal(err)
	}
	for name, broken := range map[string][]byte{"empty": nil, "unreadable": []byte("{{{{"), "wrong-key": contents} {
		volume.write(t, name, broken)
		time.Sleep(kubeconfigReloadInterval)
		if err := getFixture(t, c); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		expectExpiry(t, volume.path(), first)
	}

	volume.write(t, "second", volume.kubeconfig(t, "second", second))
	api.accept("second")
	eventuallyGet(t, c)
	expectExpiry(t, volume.path(), second)
}

func TestNoExpiryWithoutAClientCertificate(t *testing.T) {
	api := newCertificateAPI(t)
	volume := newKubeconfigVolume(t, api.Server)
	config, err := clientcmd.Load(volume.kubeconfig(t, "token", time.Now().Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	config.AuthInfos["u"].ClientCertificateData, config.AuthInfos["u"].ClientKeyData = nil, nil
	config.AuthInfos["u"].Token = "fixture"
	contents, err := clientcmd.Write(*config)
	if err != nil {
		t.Fatal(err)
	}
	volume.write(t, "token", contents)
	kubeconfigClient(t, volume.path())
	if got, ok := exportedExpiry(t, volume.path()); ok {
		t.Fatalf("exported expiry %.0f for a kubeconfig without a client certificate", got)
	}
}

func TestNoExpiryForSeparateCertificateFiles(t *testing.T) {
	api := newCertificateAPI(t)
	volume := newKubeconfigVolume(t, api.Server)
	config, err := clientcmd.Load(volume.kubeconfig(t, "files", time.Now().Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	user, dir := config.AuthInfos["u"], t.TempDir()
	user.ClientCertificate, user.ClientKey = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if err := os.WriteFile(user.ClientCertificate, user.ClientCertificateData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(user.ClientKey, user.ClientKeyData, 0o600); err != nil {
		t.Fatal(err)
	}
	user.ClientCertificateData, user.ClientKeyData = nil, nil
	contents, err := clientcmd.Write(*config)
	if err != nil {
		t.Fatal(err)
	}
	volume.write(t, "files", contents)
	api.accept("files")
	if err := getFixture(t, kubeconfigClient(t, volume.path())); err != nil {
		t.Fatal(err)
	}
	if got, ok := exportedExpiry(t, volume.path()); ok {
		t.Fatalf("exported expiry %.0f for a certificate client-go reloads itself", got)
	}
}
