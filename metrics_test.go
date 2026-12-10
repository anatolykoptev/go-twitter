package twitter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	stealth "github.com/anatolykoptev/go-stealth"
	"github.com/anatolykoptev/go-stealth/pool"
	"github.com/anatolykoptev/go-stealth/ratelimit"
	"github.com/anatolykoptev/go-twitter/internal/telemetry"
	"github.com/anatolykoptev/go-twitter/xpff"
	"github.com/anatolykoptev/go-twitter/xtid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// failFetcher makes the xtid manager fail instantly (permanent 4xx) so request
// paths run without any network access; the transaction-id header is optional.
type failFetcher struct{}

func (failFetcher) Fetch(context.Context, string) ([]byte, error) {
	return nil, errors.New("offline test fetcher HTTP 404")
}

// metricsFixture is a Client wired to an httptest server impersonating x.com and
// to a ManualReader-backed MeterProvider.
type metricsFixture struct {
	c      *Client
	reader *sdkmetric.ManualReader
	acc    *Account
	now    time.Time
}

// snowflakeAt builds a snowflake ID whose embedded time is t (ms precision).
func snowflakeAt(t time.Time) string {
	return strconv.FormatUint(uint64(t.UnixMilli()-twitterEpochMs)<<22, 10)
}

func tweetEntry(id string) string {
	return fmt.Sprintf(`{"entryId":"tweet-%s","content":{"entryType":"TimelineTimelineItem","__typename":"TimelineTimelineItem","itemContent":{"__typename":"TimelineTweet","tweet_results":{"result":{"__typename":"Tweet","rest_id":%q,"legacy":{"full_text":"t","user_id_str":"999"}}}}}}`, id, id)
}

func instructions(ids ...string) string {
	entries := make([]string, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, tweetEntry(id))
	}
	return `"instructions":[{"type":"TimelineAddEntries","entries":[` + strings.Join(entries, ",") + `]}]`
}

// newMetricsFixture starts the fake x.com. handler decides the response per
// request (path ends in the operation name).
func newMetricsFixture(t *testing.T, handler http.HandlerFunc, username string) *metricsFixture {
	t.Helper()
	bc := startFakeX(t, handler)

	acc := &Account{Username: username, AuthToken: "auth", CT0: "ct0", UserAgent: defaultUserAgent}
	acc.active = true
	acc.installRateLimiter(ratelimit.DefaultConfig)
	acc.HealthTracker = pool.DefaultHealthTracker()
	acc.client = bc

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	now := time.Date(2026, 10, 13, 4, 14, 26, 0, time.UTC)
	c := &Client{
		client:  bc,
		pool:    pool.New([]*Account{acc}, pool.DefaultConfig()),
		xtidMgr: xtid.NewManager(failFetcher{}),
		xpffGen: xpff.New("guest", defaultUserAgent),
		cfg:     ClientConfig{SessionDir: t.TempDir(), DisableGuestFallback: true},
		metrics: newClientMetrics(mp),
	}
	c.metrics.now = func() time.Time { return now }
	c.registerPoolGauge(mp)
	c.warmDoerOverride = refusingWarm{} // xtid stays unavailable, offline: failFetcher's counterpart for the authenticated fetch

	return &metricsFixture{c: c, reader: reader, acc: acc, now: now}
}

// startFakeX starts an httptest server standing in for x.com, points twitterBase
// at it, shortens the jitter/backoff, and returns a stealth client that may dial
// loopback (test-only: the SSRF guard is cleared).
func startFakeX(t *testing.T, handler http.HandlerFunc) *stealth.BrowserClient {
	t.Helper()

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	origBase, origJitter, origBackoff := twitterBase, stealth.DefaultJitter, stealth.DefaultBackoff
	twitterBase = srv.URL + "/i/api/graphql"
	stealth.DefaultJitter.Min, stealth.DefaultJitter.Max = time.Millisecond, 2*time.Millisecond
	stealth.DefaultBackoff.InitialWait, stealth.DefaultBackoff.MaxWait = time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() { twitterBase, stealth.DefaultJitter, stealth.DefaultBackoff = origBase, origJitter, origBackoff })

	bc, err := stealth.NewClient(stealth.WithoutSSRFGuard()) // test-only: the fake x.com is loopback
	require.NoError(t, err)
	return bc
}

// refusingWarm is a warm backend that answers every fetch with HTTP 500.
type refusingWarm struct{}

func (refusingWarm) DoCtx(context.Context, string, string, map[string]string, io.Reader) ([]byte, map[string]string, int, error) {
	return nil, nil, http.StatusInternalServerError, nil
}

// keepOffline stops c's xtid warm fetches from reaching the real x.com through
// its real transports: they go to a fake warm backend unless the test set its
// own. Without it an authenticated request sends a warm-page fetch (with the
// test's fake cookies) to x.com and blocks on the answer.
func keepOffline(c *Client) {
	if c.warmDoerOverride == nil {
		c.warmDoerOverride = &fakeWarmBackend{}
	}
}

// adoptFakeX points a NewClient-built Client at a fake-X transport: the shared
// client and every account's own client (NewClient gives each account one, and
// those carry the SSRF guard, so loopback fake servers are unreachable through
// them). Accounts without a client of their own stay that way.
func adoptFakeX(c *Client, bc *stealth.BrowserClient) {
	keepOffline(c)
	c.client = bc
	for _, acc := range c.cfg.Accounts {
		if acc.client != nil {
			acc.client = bc
		}
	}
}

func (f *metricsFixture) collect(t *testing.T) map[string]metricdata.Metrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, f.reader.Collect(context.Background(), &rm))
	out := map[string]metricdata.Metrics{}
	for _, sm := range rm.ScopeMetrics {
		assert.Equal(t, telemetry.MeterName, sm.Scope.Name)
		for _, m := range sm.Metrics {
			out[m.Name] = m
		}
	}
	return out
}

func histPoints(t *testing.T, all map[string]metricdata.Metrics, name string) []metricdata.HistogramDataPoint[float64] {
	t.Helper()
	m, present := all[name]
	require.True(t, present, "instrument %s recorded nothing", name)
	h, ok := m.Data.(metricdata.Histogram[float64])
	require.True(t, ok, "%s is not a float64 histogram", name)
	return h.DataPoints
}

func attrMap(s attribute.Set) map[string]string {
	out := map[string]string{}
	for _, kv := range s.ToSlice() {
		out[string(kv.Key)] = kv.Value.Emit()
	}
	return out
}

func userTweetsBody(ids ...string) string {
	return `{"data":{"user":{"result":{"timeline":{"timeline":{` + instructions(ids...) + `}}}}}}`
}

func listBody(ids ...string) string {
	return `{"data":{"list":{"tweets_timeline":{"timeline":{` + instructions(ids...) + `}}}}}`
}

// F1 — journey: a consumer installs a MeterProvider, calls GetUserTweets, and
// sees one request.duration point (UserTweets, ok). The legacy MetricsHook keeps
// firing exactly as before.
func TestMetrics_UserTweetsJourney_RecordsDurationOK(t *testing.T) {
	var f *metricsFixture
	f = newMetricsFixture(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(userTweetsBody(snowflakeAt(f.now.Add(-5 * time.Second)))))
	}, "journey_acc")

	type hookCall struct {
		endpoint             string
		success, rateLimited bool
	}
	var calls []hookCall
	f.c.cfg.MetricsHook = func(e string, s, r bool) { calls = append(calls, hookCall{e, s, r}) }

	tweets, err := f.c.GetUserTweets(context.Background(), "999", 20)
	require.NoError(t, err)
	require.Len(t, tweets, 1)

	pts := histPoints(t, f.collect(t), telemetry.MetricRequestDuration)
	require.Len(t, pts, 1, "exactly one request attempt was made")
	assert.Equal(t, map[string]string{telemetry.AttrOperation: "UserTweets", telemetry.AttrOutcome: telemetry.OutcomeOK}, attrMap(pts[0].Attributes))
	assert.Equal(t, uint64(1), pts[0].Count)
	assert.Equal(t, telemetry.RequestDurationBuckets, pts[0].Bounds)

	assert.Equal(t, []hookCall{{"UserTweets", true, false}}, calls, "legacy MetricsHook must be unchanged")
}

// F2 — a 429 is recorded as rate_limited, not ok and not other.
func TestMetrics_429RecordsRateLimited(t *testing.T) {
	f := newMetricsFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-rate-limit-reset", strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10))
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{}`))
	}, "limited_acc")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := f.c.GetUserTweets(ctx, "999", 20)
	require.Error(t, err)

	pts := histPoints(t, f.collect(t), telemetry.MetricRequestDuration)
	require.NotEmpty(t, pts)
	for _, p := range pts {
		a := attrMap(p.Attributes)
		assert.Equal(t, "UserTweets", a[telemetry.AttrOperation])
		assert.Equal(t, telemetry.OutcomeRateLimited, a[telemetry.AttrOutcome], "a 429 must be rate_limited, got %v", a)
	}
}

// F3 — journey: GetListTweets against a fixture whose newest tweet is 5 s older
// than the (injected) clock records freshness ~5 s for ListLatestTweetsTimeline.
func TestMetrics_ListTweetsJourney_RecordsFreshness(t *testing.T) {
	var f *metricsFixture
	f = newMetricsFixture(t, func(w http.ResponseWriter, r *http.Request) {
		// newest = now-5s; the older ones must not win.
		_, _ = w.Write([]byte(listBody(
			snowflakeAt(f.now.Add(-300*time.Second)),
			snowflakeAt(f.now.Add(-5*time.Second)),
			snowflakeAt(f.now.Add(-60*time.Second)),
		)))
	}, "list_acc")

	tweets, err := f.c.GetListTweets(context.Background(), "L1", 20)
	require.NoError(t, err)
	require.Len(t, tweets, 3)

	pts := histPoints(t, f.collect(t), telemetry.MetricFreshness)
	require.Len(t, pts, 1)
	assert.Equal(t, map[string]string{telemetry.AttrOperation: "ListLatestTweetsTimeline"}, attrMap(pts[0].Attributes))
	assert.Equal(t, uint64(1), pts[0].Count)
	assert.InDelta(t, 5.0, pts[0].Sum, 0.01, "freshness is the age of the NEWEST tweet")
	assert.Equal(t, telemetry.FreshnessBuckets, pts[0].Bounds)
}

// F4 — no instrument's attributes carry an account handle / user id / list id;
// the attribute key set is exactly the documented one and operation values come
// from the Endpoints registry.
func TestMetrics_AttributesAreBoundedAndAccountFree(t *testing.T) {
	const handle = "secret_handle"
	var f *metricsFixture
	f = newMetricsFixture(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(userTweetsBody(snowflakeAt(f.now.Add(-2 * time.Second)))))
	}, handle)

	_, err := f.c.GetUserTweets(context.Background(), "424242", 20)
	require.NoError(t, err)

	want := map[string][]string{
		telemetry.MetricRequestDuration: {telemetry.AttrOperation, telemetry.AttrOutcome},
		telemetry.MetricFreshness:       {telemetry.AttrOperation},
		telemetry.MetricPoolAccounts:    {telemetry.AttrAccountState},
	}
	got := f.collect(t)
	for name, wantKeys := range want {
		m, ok := got[name]
		require.True(t, ok, "instrument %s missing", name)
		for _, set := range allAttrSets(t, m) {
			var keys []string
			for k, v := range attrMap(set) {
				keys = append(keys, k)
				assert.NotContains(t, v, handle, "%s leaked the account handle in %s", name, k)
				assert.NotContains(t, v, "424242", "%s leaked the user id in %s", name, k)
				if k == telemetry.AttrOperation {
					_, known := Endpoints[v]
					assert.True(t, known, "%s: operation %q is not in the Endpoints registry", name, v)
				}
			}
			sort.Strings(keys)
			wantSorted := append([]string(nil), wantKeys...)
			sort.Strings(wantSorted)
			assert.Equal(t, wantSorted, keys, "%s attribute key set", name)
		}
	}
}

// A pool wait is invisible without a metric: a call whose accounts are all
// usable-but-endpoint-limited waits inside nextAccountWithWait, and one
// twitter.client.pool.wait.duration sample with result=acquired must be
// recorded. A wait cut short by the caller's context records ctx_done instead.
//
// Mutation: in request.go nextAccountWithWait remove the deferred
// recordPoolWait call => RED.
func TestMetrics_PoolWaitDuration_Acquired(t *testing.T) {
	var f *metricsFixture
	f = newMetricsFixture(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(userTweetsBody(snowflakeAt(f.now.Add(-2 * time.Second)))))
	}, "wait_acc")
	f.acc.MarkEndpointRateLimited("UserTweets", time.Now().Add(150*time.Millisecond))

	_, err := f.c.GetUserTweets(context.Background(), "999", 20)
	require.NoError(t, err)

	pts := histPoints(t, f.collect(t), telemetry.MetricPoolWait)
	require.Len(t, pts, 1, "one wait, one sample")
	assert.Equal(t, map[string]string{telemetry.AttrOperation: "UserTweets", telemetry.AttrResult: telemetry.WaitResultAcquired}, attrMap(pts[0].Attributes))
	assert.Equal(t, uint64(1), pts[0].Count)
	assert.Greater(t, pts[0].Sum, 0.1, "the sample is the real ~150ms wait")
	assert.Equal(t, telemetry.PoolWaitBuckets, pts[0].Bounds)
}

func TestMetrics_PoolWaitDuration_CtxDone(t *testing.T) {
	var f *metricsFixture
	f = newMetricsFixture(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(userTweetsBody(snowflakeAt(f.now.Add(-2 * time.Second)))))
	}, "wait_ctx_acc")
	f.acc.MarkEndpointRateLimited("UserTweets", time.Now().Add(10*time.Second))

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, err := f.c.GetUserTweets(ctx, "999", 20)
	require.Error(t, err)

	pts := histPoints(t, f.collect(t), telemetry.MetricPoolWait)
	require.Len(t, pts, 1)
	assert.Equal(t, map[string]string{telemetry.AttrOperation: "UserTweets", telemetry.AttrResult: telemetry.WaitResultCtxDone}, attrMap(pts[0].Attributes))
	assert.Equal(t, uint64(1), pts[0].Count)
	assert.Less(t, pts[0].Sum, 1.0, "the sample is the ~60ms actually waited, not the 10s limit")
}

// A waited call that still finds no usable account within the wait budget
// records gave_up: the call slept once, the account was re-limited past the
// budget while it slept, and selection gave up. The jitter hook is the
// deterministic seam inside the wait loop — the re-limit lands between the
// wait computation and the wake re-check, no goroutine needed.
//
// Mutation: in request.go nextAccountWithWait record waitResultAcquired
// instead of waitResultGaveUp on that path => RED.
func TestMetrics_PoolWaitDuration_GaveUp(t *testing.T) {
	origCap, origJitter := poolWaitCap, poolWakeJitter
	poolWaitCap = 300 * time.Millisecond
	t.Cleanup(func() { poolWaitCap, poolWakeJitter = origCap, origJitter })

	var f *metricsFixture
	f = newMetricsFixture(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(userTweetsBody(snowflakeAt(f.now.Add(-2 * time.Second)))))
	}, "wait_gaveup_acc")
	// Usable again in 150 ms — inside the 300 ms budget — so the call waits.
	f.acc.MarkEndpointRateLimited("UserTweets", time.Now().Add(150*time.Millisecond))
	// ...but while it sleeps the endpoint is re-limited beyond the budget.
	poolWakeJitter = func() time.Duration {
		f.acc.MarkEndpointRateLimited("UserTweets", time.Now().Add(10*time.Second))
		return 0
	}

	_, err := f.c.GetUserTweets(context.Background(), "999", 20)
	require.Error(t, err)

	pts := histPoints(t, f.collect(t), telemetry.MetricPoolWait)
	require.Len(t, pts, 1, "one wait, one sample")
	assert.Equal(t, map[string]string{telemetry.AttrOperation: "UserTweets", telemetry.AttrResult: telemetry.WaitResultGaveUp}, attrMap(pts[0].Attributes))
	assert.Equal(t, uint64(1), pts[0].Count)
	assert.Greater(t, pts[0].Sum, 0.1, "the sample is the real ~150ms wait, not the re-limit")
}

func allAttrSets(t *testing.T, m metricdata.Metrics) []attribute.Set {
	t.Helper()
	var out []attribute.Set
	switch d := m.Data.(type) {
	case metricdata.Histogram[float64]:
		for _, p := range d.DataPoints {
			out = append(out, p.Attributes)
		}
	case metricdata.Gauge[int64]:
		for _, p := range d.DataPoints {
			out = append(out, p.Attributes)
		}
	case metricdata.Sum[int64]:
		for _, p := range d.DataPoints {
			out = append(out, p.Attributes)
		}
	default:
		t.Fatalf("unexpected data type %T for %s", m.Data, m.Name)
	}
	require.NotEmpty(t, out, m.Name)
	return out
}

// F5 — SnowflakeTime against a known real tweet and malformed input.
func TestSnowflakeTime(t *testing.T) {
	got, err := SnowflakeTime("2109860265647075443")
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 10, 13, 4, 14, 21, 0, time.UTC), got.Truncate(time.Second))
	assert.Equal(t, time.UTC, got.Location())

	for _, bad := range []string{"", "abc", "-1", "12.5", "99999999999999999999999"} {
		_, err := SnowflakeTime(bad)
		assert.Error(t, err, "input %q", bad)
	}
}

func TestAttemptOutcome(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		err    error
		direct bool // true: the attempt did not go through a per-account proxy
		want   string
	}{
		{"ok", 200, `{"data":{}}`, nil, false, telemetry.OutcomeOK},
		{"created", 201, ``, nil, false, telemetry.OutcomeOK},
		{"429", 429, `{}`, nil, false, telemetry.OutcomeRateLimited},
		{"403 bare", 403, `{}`, nil, false, telemetry.OutcomeForbidden},
		{"401 bare", 401, `{}`, nil, false, telemetry.OutcomeAuth},
		{"404", 404, `{}`, nil, false, telemetry.OutcomeNotFound},
		{"graphql-shaped 400", 400, `{"errors":[{"code":336,"message":"Bad request"}]}`, nil, false, telemetry.OutcomeEndpoint},
		{"graphql 400 caller-validation 214", 400, `{"errors":[{"code":214,"message":"Bad Request"}]}`, nil, false, telemetry.OutcomeBadRequest},
		{"graphql 400 nested extensions 214", 400, `{"errors":[{"extensions":{"code":214}}]}`, nil, false, telemetry.OutcomeBadRequest},
		{"unshaped 400", 400, `oops`, nil, false, telemetry.OutcomeOther},
		{"500", 500, `oops`, nil, false, telemetry.OutcomeOverloaded},
		{"503", 503, `{}`, nil, false, telemetry.OutcomeOverloaded},
		{"LoadShed on 200", 200, `{"errors":[{"code":-1,"message":"LoadShed"}]}`, nil, false, telemetry.OutcomeOverloaded},
		{"LoadShed message on 403", 403, `{"errors":[{"code":99,"message":"LoadShed: overloaded"}]}`, nil, false, telemetry.OutcomeOverloaded},
		{"code 32", 401, `{"errors":[{"code":32}]}`, nil, false, telemetry.OutcomeAuth},
		{"code 353", 403, `{"errors":[{"code":353}]}`, nil, false, telemetry.OutcomeCSRF},
		{"code 88 in a 200 without headers is a rate limit", 200, `{"errors":[{"code":88}]}`, nil, false, telemetry.OutcomeRateLimited},
		{"code 64", 200, `{"errors":[{"code":64}]}`, nil, false, telemetry.OutcomeSuspended},
		{"code 326", 200, `{"errors":[{"code":326}]}`, nil, false, telemetry.OutcomeLocked},
		{"code 161", 200, `{"errors":[{"code":161}]}`, nil, false, telemetry.OutcomeBlocked},
		{"code 131", 200, `{"errors":[{"code":131}]}`, nil, false, telemetry.OutcomeInternal},
		{"errors-only 200 unlisted code", 200, `{"errors":[{"code":999}]}`, nil, false, telemetry.OutcomeUnexpected},
		{"errors-only 200 miss code", 200, `{"errors":[{"code":144}]}`, nil, false, telemetry.OutcomeNotFound},
		{"partial errors 200 unlisted code", 200, `{"data":{"x":1},"errors":[{"code":999}]}`, nil, false, telemetry.OutcomeOK},
		{"transport", 0, ``, errors.New("EOF"), false, telemetry.OutcomeTransport},
		{"proxy", 0, ``, errors.New("Proxy responded with non 200 code: 407"), false, telemetry.OutcomeProxy},
		// A direct account's DNS / connection-refused is not a proxy failure.
		{"direct no such host", 0, ``, errors.New("dial tcp: lookup x.com: no such host"), true, telemetry.OutcomeTransport},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, attemptOutcome(tc.status, []byte(tc.body), nil, tc.err, !tc.direct))
		})
	}
}

// Every errorClass must map to a specific outcome: a new class added to the
// taxonomy without a mapping lands in "other" and fails here.
func TestOutcomeForClass_CoversEveryClass(t *testing.T) {
	seen := map[string]errorClass{}
	for c := errNone; c < errClassCount; c++ {
		o := outcomeForClass(c)
		assert.NotEqual(t, telemetry.OutcomeOther, o, "errorClass %d has no outcome mapping", c)
		if c != errAuthExpired && c != errNotAuthorized {
			if prev, dup := seen[o]; dup {
				t.Errorf("classes %d and %d share outcome %q", prev, c, o)
			}
			seen[o] = c
		}
	}
}

func TestPoolAccountStates(t *testing.T) {
	now := time.Now()
	mk := func(name string, active bool) *Account { a := &Account{Username: name}; a.active = active; return a }
	backoff := mk("b", true)
	backoff.proxyBackoff = now.Add(time.Minute)
	cooling := mk("c", false)
	cooling.reactivateAt = now.Add(time.Minute)
	// Mutation: reverting the past-reactivateAt handling in accountState (the
	// cooldown check back to `!reactivateAt.IsZero()` alone) turns the
	// "reactivated lazily" row RED: it would report cooling_down instead of active.
	expired := mk("e", false)
	expired.reactivateAt = now.Add(-time.Minute)
	// Mutation: returning active straight from the expired branch (skipping the
	// proxy-backoff check) turns the "expired cooldown + proxy backoff" row RED.
	expiredBackoff := mk("x", false)
	expiredBackoff.reactivateAt = now.Add(-time.Minute)
	expiredBackoff.proxyBackoff = now.Add(time.Minute)
	// Mutation: comparing with `!reactivateAt.After(now)` (inclusive) turns the
	// "reactivateAt == now" row RED: pool.Next re-activates only on now.After.
	boundary := mk("g", false)
	boundary.reactivateAt = now
	dead := mk("d", false)
	failed := mk("f", false)
	failed.proxyClientFailed = true
	cases := []struct {
		name string
		acc  *Account
		want string
	}{
		{"active", mk("a", true), telemetry.AccountStateActive},
		{"proxy backoff", backoff, telemetry.AccountStateProxyBackoff},
		{"cooling down: future reactivateAt", cooling, telemetry.AccountStateCoolingDown},
		{"deactivated: zero reactivateAt", dead, telemetry.AccountStateDeactivated},
		{"deactivated: proxy client failed", failed, telemetry.AccountStateDeactivated},
		{"reactivated lazily: past reactivateAt", expired, telemetry.AccountStateActive},
		{"expired cooldown + proxy backoff", expiredBackoff, telemetry.AccountStateProxyBackoff},
		{"cooling down: reactivateAt == now", boundary, telemetry.AccountStateCoolingDown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, accountState(tc.acc, now))
		})
	}

	c := &Client{pool: pool.New([]*Account{mk("a", true), backoff, cooling, expired, expiredBackoff, boundary, dead, failed}, pool.DefaultConfig())}
	got := c.poolAccountStates(now)
	assert.Equal(t, map[string]int64{
		telemetry.AccountStateActive: 2, telemetry.AccountStateProxyBackoff: 2, telemetry.AccountStateCoolingDown: 2, telemetry.AccountStateDeactivated: 2,
	}, got)
}

func TestMetrics_RelogAndProxyCounters(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	acc := &Account{Username: "p", Proxy: "http://u:p@127.0.0.1:1"}
	c := &Client{
		metrics:     newClientMetrics(mp),
		cfg:         ClientConfig{ProxyBackoffInitial: time.Second, ProxyBackoffMax: time.Minute},
		reloginGate: AutoReloginGateFunc(func(context.Context, string) (bool, string) { return false, "test" }),
	}

	c.markProxyDown(acc)
	require.Error(t, c.relogin(context.Background(), acc, ""))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	sums := map[string]metricdata.Sum[int64]{}
	for _, m := range rm.ScopeMetrics[0].Metrics {
		if s, ok := m.Data.(metricdata.Sum[int64]); ok {
			sums[m.Name] = s
		}
	}
	require.Len(t, sums[telemetry.MetricProxyFailures].DataPoints, 1)
	assert.Equal(t, int64(1), sums[telemetry.MetricProxyFailures].DataPoints[0].Value)
	require.Len(t, sums[telemetry.MetricRelogins].DataPoints, 1)
	assert.Equal(t, map[string]string{telemetry.AttrOutcome: telemetry.OutcomeBreakerOpen}, attrMap(sums[telemetry.MetricRelogins].DataPoints[0].Attributes))
}

// failingMeter errors on every histogram, to prove construction degrades to
// no-op instruments instead of panicking or failing.
type failingMeter struct{ noop.Meter }

func (failingMeter) Float64Histogram(string, ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	return nil, errors.New("boom")
}

type failingProvider struct{ noop.MeterProvider }

func (failingProvider) Meter(string, ...metric.MeterOption) metric.Meter { return failingMeter{} }

func TestNewClientMetrics_InstrumentErrorFallsBackToNoop(t *testing.T) {
	var m *clientMetrics
	require.NotPanics(t, func() { m = newClientMetrics(failingProvider{}) })
	require.NotPanics(t, func() {
		m.recordRequest("UserTweets", time.Second, telemetry.OutcomeOK)
		m.recordFreshness("UserTweets", []*Tweet{{ID: snowflakeAt(time.Now())}})
	})
}

func TestClientMetrics_NilReceiverIsSafe(t *testing.T) {
	var m *clientMetrics
	require.NotPanics(t, func() {
		m.recordRequest("x", time.Second, telemetry.OutcomeOK)
		m.recordFreshness("x", nil)
		m.recordRelogin(telemetry.OutcomeOK)
		m.recordProxyFailure()
	})
}

// promotedEntry is a timeline ad: its tweet ID is minted at serve time, so it is
// always "fresh" and must not mask the staleness of the organic tweets.
func promotedEntry(id string) string {
	return fmt.Sprintf(`{"entryId":"promoted-tweet-%s","content":{"entryType":"TimelineTimelineItem","__typename":"TimelineTimelineItem","itemContent":{"__typename":"TimelineTweet","promotedMetadata":{"advertiser_results":{}},"tweet_results":{"result":{"__typename":"Tweet","rest_id":%q,"legacy":{"full_text":"ad","user_id_str":"1"}}}}}}`, id, id)
}

func TestMetrics_FreshnessIgnoresPromotedTweets(t *testing.T) {
	var f *metricsFixture
	f = newMetricsFixture(t, func(w http.ResponseWriter, r *http.Request) {
		body := `{"data":{"list":{"tweets_timeline":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[` +
			promotedEntry(snowflakeAt(f.now.Add(-1*time.Second))) + `,` + // ad, newer than everything
			tweetEntry(snowflakeAt(f.now.Add(-40*time.Second))) +
			`]}]}}}}}`
		_, _ = w.Write([]byte(body))
	}, "ads_acc")

	tweets, err := f.c.GetListTweets(context.Background(), "L1", 20)
	require.NoError(t, err)
	require.Len(t, tweets, 2, "promoted tweets are still returned to the caller; only the metric ignores them")

	pts := histPoints(t, f.collect(t), telemetry.MetricFreshness)
	require.Len(t, pts, 1)
	assert.InDelta(t, 40.0, pts[0].Sum, 0.01, "freshness must be the organic tweet's age, not the ad's")
}

// The gauge callback reads account state while the pool deactivates accounts
// under its own lock. Only meaningful under -race.
func TestMetrics_PoolGaugeRacesWithDeactivation(t *testing.T) {
	accs := make([]*Account, 4)
	for i := range accs {
		accs[i] = &Account{Username: fmt.Sprintf("race%d", i)}
		accs[i].active = true
	}
	p := pool.New(accs, pool.DefaultConfig())
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	c := &Client{pool: p}
	c.registerPoolGauge(mp)

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			a := accs[i%len(accs)]
			if i%2 == 0 {
				p.SoftDeactivate(a, time.Minute)
			} else {
				p.DeactivateItem(a)
			}
		}
	}()
	for i := 0; i < 200; i++ {
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
	}
	close(stop)
	<-done
}

// Close unregisters the gauge callback; it is idempotent and nil-safe.
func TestClient_CloseUnregistersPoolGauge(t *testing.T) {
	f := newMetricsFixture(t, func(http.ResponseWriter, *http.Request) {}, "close_acc")
	_, ok := f.collect(t)[telemetry.MetricPoolAccounts]
	require.True(t, ok, "gauge present before Close")

	require.NoError(t, f.c.Close())
	require.NoError(t, f.c.Close(), "Close must be idempotent")
	_, ok = f.collect(t)[telemetry.MetricPoolAccounts]
	assert.False(t, ok, "gauge must stop reporting after Close")

	var nilClient *Client
	assert.NoError(t, nilClient.Close())
}

// NewClient itself wires the instruments and the gauge. The default proxy points
// at a dead loopback port so the xtid/warm-page bootstrap fails fast without
// touching the real x.com; the request client is then swapped for one that
// reaches the fake server.
func TestNewClient_WiresMetrics(t *testing.T) {
	bc := startFakeX(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(userTweetsBody(snowflakeAt(time.Now().Add(-3 * time.Second)))))
	})
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	acc := &Account{Username: "wired_acc", AuthToken: "auth", CT0: "ct0", UserAgent: defaultUserAgent}
	c, err := NewClient(ClientConfig{
		Accounts:             []*Account{acc},
		DefaultProxy:         "http://127.0.0.1:1",
		SessionDir:           t.TempDir(),
		DisableGuestFallback: true,
		MeterProvider:        mp,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	adoptFakeX(c, bc)
	c.xtidMgr = xtid.NewManager(failFetcher{})

	_, err = c.GetUserTweets(context.Background(), "999", 20)
	require.NoError(t, err)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	got := map[string]metricdata.Metrics{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			got[m.Name] = m
		}
	}
	assert.Len(t, histPoints(t, got, telemetry.MetricRequestDuration), 1)
	assert.Len(t, histPoints(t, got, telemetry.MetricFreshness), 1)
	_, ok := got[telemetry.MetricPoolAccounts]
	assert.True(t, ok, "NewClient must register the pool.accounts gauge")
}
