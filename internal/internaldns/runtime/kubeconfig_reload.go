// SPDX-License-Identifier: AGPL-3.0-only

package runtime

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	certutil "k8s.io/client-go/util/cert"
	ctrl "sigs.k8s.io/controller-runtime"
)

const kubeconfigReloadInterval = time.Second

// kubeconfigTransport sends each request with the TLS credentials its
// kubeconfig holds now. client-go reloads certificate files on its own, but
// keeps a certificate embedded in the kubeconfig for the life of the client.
type kubeconfigTransport struct {
	path string

	mu       sync.Mutex
	checked  time.Time
	contents []byte
	current  http.RoundTripper
	expires  time.Time
}

// reloadingRESTConfig loads a kubeconfig whose renewed TLS credentials reach
// every client built from the returned config or a copy of it.
func reloadingRESTConfig(path string) (*rest.Config, error) {
	t := &kubeconfigTransport{path: path}
	config, err := t.load()
	if err != nil {
		return nil, err
	}
	kubeconfigCertificates.add(t)
	config.Wrap(func(http.RoundTripper) http.RoundTripper { return t })
	return config, nil
}

func (t *kubeconfigTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.transport().RoundTrip(req)
}

// transport moves new requests to a new connection when the kubeconfig has
// changed. Requests and watches in flight finish on the old one, which then
// closes when idle. An unreadable kubeconfig leaves the last good one in use.
func (t *kubeconfigTransport) transport() http.RoundTripper {
	t.mu.Lock()
	defer t.mu.Unlock()
	if time.Since(t.checked) < kubeconfigReloadInterval {
		return t.current
	}
	t.checked = time.Now()
	contents, err := os.ReadFile(t.path)
	if err == nil && bytes.Equal(contents, t.contents) {
		return t.current
	}
	log := ctrl.Log.WithName("kubeconfig").WithValues("path", t.path)
	if err == nil {
		_, err = t.load()
	}
	if err != nil {
		log.Error(err, "reload failed; keeping the credentials in use")
	} else {
		log.Info("kubeconfig changed; new requests use its credentials")
	}
	return t.current
}

func (t *kubeconfigTransport) load() (*rest.Config, error) {
	contents, err := os.ReadFile(t.path)
	if err != nil {
		return nil, fmt.Errorf("read kubeconfig: %w", err)
	}
	config, err := clientcmd.BuildConfigFromFlags("", t.path)
	if err != nil {
		return nil, err
	}
	current, err := rest.TransportFor(config)
	if err != nil {
		return nil, fmt.Errorf("build kubeconfig transport: %w", err)
	}
	t.contents, t.current, t.expires = contents, current, embeddedCertificateExpiry(config)
	return config, nil
}

func (t *kubeconfigTransport) certificateExpiry() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.expires
}

// embeddedCertificateExpiry is zero without a certificate in the kubeconfig
// itself. client-go reloads one named as a file and does not say which it uses.
func embeddedCertificateExpiry(config *rest.Config) time.Time {
	if len(config.CertData) == 0 {
		return time.Time{}
	}
	certificates, err := certutil.ParseCertsPEM(config.CertData)
	if err != nil {
		ctrl.Log.WithName("kubeconfig").Error(err, "client certificate expiry is unknown")
		return time.Time{}
	}
	return certificates[0].NotAfter
}
