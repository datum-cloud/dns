// SPDX-License-Identifier: AGPL-3.0-only

package runtime

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var kubeconfigCertificates = &certificateCollector{
	expiration: prometheus.NewDesc("internal_dns_kubeconfig_certificate_expiration_timestamp_seconds",
		"Unix timestamp when the client certificate in use from a kubeconfig expires. The earliest one when several clients use the same kubeconfig.",
		[]string{"kubeconfig"}, nil),
}

func init() {
	metrics.Registry.MustRegister(kubeconfigCertificates)
}

type certificateCollector struct {
	expiration *prometheus.Desc

	mu         sync.Mutex
	transports []*kubeconfigTransport
}

func (c *certificateCollector) add(t *kubeconfigTransport) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.transports = append(c.transports, t)
}

func (c *certificateCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.expiration }

func (c *certificateCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	defer c.mu.Unlock()
	earliest := map[string]time.Time{}
	for _, t := range c.transports {
		expires := t.certificateExpiry()
		if expires.IsZero() {
			continue
		}
		if known, ok := earliest[t.path]; !ok || expires.Before(known) {
			earliest[t.path] = expires
		}
	}
	for path, expires := range earliest {
		ch <- prometheus.MustNewConstMetric(c.expiration, prometheus.GaugeValue, float64(expires.Unix()), path)
	}
}
