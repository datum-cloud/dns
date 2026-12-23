// SPDX-License-Identifier: AGPL-3.0-only

package runtime

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// certificateAPI answers like an API server: it checks the client certificate
// on every request, so an open connection stops working once the certificate
// it was opened with expires, while a watch already admitted carries on.
type certificateAPI struct {
	*httptest.Server
	emit chan struct{}

	mu       sync.Mutex
	accepted string
}

func newCertificateAPI(t *testing.T) *certificateAPI {
	t.Helper()
	api := &certificateAPI{emit: make(chan struct{})}
	api.Server = httptest.NewUnstartedServer(http.HandlerFunc(api.serve))
	api.TLS = &tls.Config{ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}
	api.EnableHTTP2 = true
	api.StartTLS()
	t.Cleanup(func() {
		api.CloseClientConnections()
		api.Close()
	})
	return api
}

func (a *certificateAPI) accept(commonName string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.accepted = commonName
}

func (a *certificateAPI) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	accepted := a.accepted
	a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if len(r.TLS.PeerCertificates) == 0 || r.TLS.PeerCertificates[0].Subject.CommonName != accepted {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(apierrors.NewUnauthorized("certificate has expired").Status())
		return
	}
	object := &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: metav1.ObjectMeta{Name: "fixture"}}
	if r.URL.Query().Get("watch") == "" {
		_ = json.NewEncoder(w).Encode(object)
		return
	}
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-a.emit:
			_ = json.NewEncoder(w).Encode(map[string]any{"type": watch.Modified, "object": object})
			w.(http.Flusher).Flush()
		}
	}
}

// kubeconfigVolume replaces a mounted kubeconfig the way kubelet does, by
// swapping the symlink to the directory that holds it.
type kubeconfigVolume struct {
	dir    string
	server *httptest.Server
}

func (v kubeconfigVolume) path() string { return filepath.Join(v.dir, "kubeconfig") }

func (v kubeconfigVolume) write(t *testing.T, name string, contents []byte) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(v.dir, name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v.dir, name, "kubeconfig"), contents, 0o600); err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(v.dir, "..data_tmp")
	if err := os.Symlink(name, next); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, filepath.Join(v.dir, "..data")); err != nil {
		t.Fatal(err)
	}
}

func (v kubeconfigVolume) issue(t *testing.T, commonName string) {
	t.Helper()
	v.write(t, commonName, v.kubeconfig(t, commonName, time.Now().Add(time.Hour)))
}

func (v kubeconfigVolume) kubeconfig(t *testing.T, commonName string, expires time.Time) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: commonName},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: expires}
	certificate, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	config := clientcmdapi.NewConfig()
	config.Clusters["c"] = &clientcmdapi.Cluster{Server: v.server.URL,
		CertificateAuthorityData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: v.server.Certificate().Raw})}
	config.AuthInfos["u"] = &clientcmdapi.AuthInfo{
		ClientCertificateData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate}),
		ClientKeyData:         pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})}
	config.Contexts["c"] = &clientcmdapi.Context{Cluster: "c", AuthInfo: "u"}
	config.CurrentContext = "c"
	contents, err := clientcmd.Write(*config)
	if err != nil {
		t.Fatal(err)
	}
	return contents
}

func newKubeconfigVolume(t *testing.T, server *httptest.Server) kubeconfigVolume {
	t.Helper()
	v := kubeconfigVolume{dir: t.TempDir(), server: server}
	if err := os.Symlink(filepath.Join("..data", "kubeconfig"), v.path()); err != nil {
		t.Fatal(err)
	}
	return v
}

func getFixture(t *testing.T, c kubernetes.Interface) error {
	t.Helper()
	_, err := c.CoreV1().ConfigMaps("default").Get(t.Context(), "fixture", metav1.GetOptions{})
	return err
}

func eventuallyGet(t *testing.T, c kubernetes.Interface) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := getFixture(t, c)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("client still refused after its certificate was renewed on disk: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func expectWatchEvent(t *testing.T, api *certificateAPI, w watch.Interface) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case api.emit <- struct{}{}:
	case <-ctx.Done():
		t.Fatal("no watch is open on the API")
	}
	select {
	case event, ok := <-w.ResultChan():
		if !ok || event.Type != watch.Modified {
			t.Fatalf("watch delivered %v, open %t", event, ok)
		}
	case <-ctx.Done():
		t.Fatal("watch delivered nothing")
	}
}

func TestClientsFollowARenewedKubeconfigCertificate(t *testing.T) {
	for name, derive := range map[string]func(*testing.T, *rest.Config) *rest.Config{
		"platform": func(_ *testing.T, c *rest.Config) *rest.Config { return c },
		"discovered project": func(t *testing.T, c *rest.Config) *rest.Config {
			project, err := projectRESTConfig(c, "project")
			if err != nil {
				t.Fatal(err)
			}
			return rest.CopyConfig(project)
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := newCertificateAPI(t)
			volume := newKubeconfigVolume(t, api.Server)
			volume.issue(t, "first")
			api.accept("first")

			config, err := restConfig(volume.path())
			if err != nil {
				t.Fatal(err)
			}
			config = derive(t, config)
			applyKubeAPILimit(config, KubeAPIClientConfig{QPS: 100, Burst: 100})
			c, err := kubernetes.NewForConfig(config)
			if err != nil {
				t.Fatal(err)
			}
			if err := getFixture(t, c); err != nil {
				t.Fatal(err)
			}
			open, err := c.CoreV1().ConfigMaps("default").Watch(t.Context(), metav1.ListOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer open.Stop()
			expectWatchEvent(t, api, open)

			volume.issue(t, "second")
			api.accept("second")
			eventuallyGet(t, c)
			expectWatchEvent(t, api, open)

			open.Stop()
			renewed, err := c.CoreV1().ConfigMaps("default").Watch(t.Context(), metav1.ListOptions{})
			if err != nil {
				t.Fatalf("watch did not resume on the renewed certificate: %v", err)
			}
			renewed.Stop()
		})
	}
}

func TestUnreadableKubeconfigKeepsTheLastCredentials(t *testing.T) {
	api := newCertificateAPI(t)
	volume := newKubeconfigVolume(t, api.Server)
	volume.issue(t, "first")
	api.accept("first")
	config, err := restConfig(volume.path())
	if err != nil {
		t.Fatal(err)
	}
	c, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}

	volume.write(t, "broken", []byte(strings.Repeat("{", 8)))
	time.Sleep(kubeconfigReloadInterval)
	if err := getFixture(t, c); err != nil {
		t.Fatalf("an unreadable kubeconfig stopped the client: %v", err)
	}

	volume.issue(t, "second")
	api.accept("second")
	eventuallyGet(t, c)
}
