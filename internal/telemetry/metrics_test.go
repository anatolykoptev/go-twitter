package telemetry

import (
	"bytes"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

// captureDefaultLogs redirects the default slog logger into a buffer for the
// duration of the test (the fallback paths log via slog.Warn) and restores it.
func captureDefaultLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// gaugeFailMeter fails gauge creation only, exercising the first RegisterPoolGauge
// fallback (a failing Int64ObservableGauge logs and leaves the gauges absent).
type gaugeFailMeter struct{ noop.Meter }

func (gaugeFailMeter) Int64ObservableGauge(string, ...metric.Int64ObservableGaugeOption) (metric.Int64ObservableGauge, error) {
	return nil, errors.New("gauge creation boom")
}

// callbackFailMeter creates the gauges but fails RegisterCallback, exercising
// the second RegisterPoolGauge fallback.
type callbackFailMeter struct{ noop.Meter }

func (callbackFailMeter) Int64ObservableGauge(string, ...metric.Int64ObservableGaugeOption) (metric.Int64ObservableGauge, error) {
	return noop.Int64ObservableGauge{}, nil
}

func (callbackFailMeter) RegisterCallback(metric.Callback, ...metric.Observable) (metric.Registration, error) {
	return nil, errors.New("callback registration boom")
}

type fakeProvider struct {
	noop.MeterProvider
	m metric.Meter
}

func (p fakeProvider) Meter(string, ...metric.MeterOption) metric.Meter { return p.m }

// TestRegisterPoolGauge_FailurePaths covers both untested fallbacks: a failing
// Int64ObservableGauge and a failing RegisterCallback must log, not panic, and
// leave the caller without a registration (nil) so the client stays usable.
func TestRegisterPoolGauge_FailurePaths(t *testing.T) {
	states := func(time.Time) map[string]int64 { return map[string]int64{} }
	inFlight := func() int64 { return 0 }

	cases := []struct {
		name  string
		meter metric.Meter
		logs  string
	}{
		{"gauge creation fails", gaugeFailMeter{}, "gauge creation boom"},
		{"callback registration fails", callbackFailMeter{}, "callback registration boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureDefaultLogs(t)
			var reg metric.Registration
			require.NotPanics(t, func() {
				reg = RegisterPoolGauge(fakeProvider{m: tc.meter}, states, inFlight)
			})
			assert.Nil(t, reg, "a failed setup must leave no registration")
			assert.Contains(t, buf.String(), "WARN", "the fallback must log a warning")
			assert.Contains(t, buf.String(), tc.logs, "the log must carry the instrument error")
		})
	}
}

// TestRegisterPoolGauge_FailureLeavesMetricsUsable proves the client keeps
// working after a failed gauge registration: the rest of the instruments still
// build and record without panicking on the same provider.
func TestRegisterPoolGauge_FailureLeavesMetricsUsable(t *testing.T) {
	captureDefaultLogs(t)
	mp := fakeProvider{m: gaugeFailMeter{}}
	require.Nil(t, RegisterPoolGauge(mp, func(time.Time) map[string]int64 { return nil }, func() int64 { return 0 }))

	m := New(mp)
	require.NotNil(t, m)
	require.NotPanics(t, func() {
		m.RecordRequest("UserTweets", time.Second, OutcomeOK)
		m.RecordRateLimit("UserTweets", 1, 10)
		m.RecordRelogin(OutcomeOK)
	})
}
