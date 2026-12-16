package keystore

import "github.com/werbot/werbot/internal/platform/metrics"

// signBuckets are the bounds of werbot_key_store_sign_seconds, up to SignTimeout.
var signBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5}

// signSeconds is the histogram of the successful signatures of kind.
func signSeconds(m *metrics.Registry, kind string) *metrics.Histogram {
	return m.Histogram("werbot_key_store_sign_seconds", "Key store signatures by kind: time to sign, the store call included.",
		signBuckets, "kind", kind)
}

// signErrors is the counter of the failed signatures of kind.
func signErrors(m *metrics.Registry, kind string) *metrics.Counter {
	return m.Counter("werbot_key_store_sign_errors_total", "Key store signatures that failed, by kind.", "kind", kind)
}
