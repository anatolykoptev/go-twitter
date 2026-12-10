package twitter

import (
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/anatolykoptev/go-twitter/internal/parse"
	"github.com/anatolykoptev/go-twitter/internal/telemetry"
)

// Metrics: see docs/metrics.md. The instruments, metric names and label values
// live in internal/telemetry; this file adapts them to the root types (Tweet,
// rateLimitObs, Account, the error taxonomy).

// clientMetrics is the root-side handle on the telemetry instruments. A nil
// *clientMetrics is valid and records nothing, so a bare &Client{} (tests,
// embedding) never panics.
type clientMetrics struct {
	t   *telemetry.Metrics
	now func() time.Time // injectable clock for freshness
}

// newClientMetrics builds the instruments on mp (nil = otel global provider).
// An instrument that fails to create degrades to a no-op and is logged once;
// construction never fails and never panics.
func newClientMetrics(mp metric.MeterProvider) *clientMetrics {
	return &clientMetrics{t: telemetry.New(mp), now: time.Now}
}

// registerPoolGauge wires the async twitter.client.pool.accounts gauge to the
// client's pool. Failure is logged and leaves the gauge absent.
func (c *Client) registerPoolGauge(mp metric.MeterProvider) {
	reg := telemetry.RegisterPoolGauge(mp, c.poolAccountStates, func() int64 {
		var inFlight int64
		for _, acc := range c.pool.Items() {
			inFlight += int64(acc.InFlight())
		}
		return inFlight
	})
	if reg == nil {
		return
	}
	c.mu.Lock()
	c.poolGaugeReg = reg
	c.mu.Unlock()
}

// Close closes the idle connections of every HTTP client this Client built (the
// shared one, each account's, and the open-account login client) and
// unregisters the pool.accounts gauge callback so the client can be garbage
// collected and a replacement client can report on the same MeterProvider. It
// is idempotent and safe on a nil client.
//
// It does not stop in-flight requests or background xtid / queryId refreshes,
// and it does not close the HTTP clients: the Client stays usable, a connection
// opened after Close idles out on its own, and the process-wide xtid manager,
// pacer and fetch client of the *WithSocial path are left alone.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.owned.closeIdle()
	c.mu.Lock()
	reg := c.poolGaugeReg
	c.poolGaugeReg = nil
	c.mu.Unlock()
	if reg == nil {
		return nil
	}
	return reg.Unregister()
}

// poolAccountStates buckets every pool account into exactly one state.
func (c *Client) poolAccountStates(now time.Time) map[string]int64 {
	counts := make(map[string]int64, len(telemetry.AccountStates))
	if c == nil || c.pool == nil {
		return counts
	}
	for _, acc := range c.pool.Items() {
		counts[accountState(acc, now)]++
	}
	return counts
}

func accountState(acc *Account, now time.Time) string {
	// One locked snapshot: reading the fields separately could pair a stale
	// active flag with a fresh reactivateAt while the pool deactivates it.
	acc.mu.Lock()
	active, reactivateAt, backoff := acc.active, acc.reactivateAt, acc.proxyBackoff
	proxyClientFailed := acc.proxyClientFailed
	acc.mu.Unlock()
	if proxyClientFailed {
		return telemetry.AccountStateDeactivated // permanent: never reactivated
	}
	if !active {
		if reactivateAt.IsZero() {
			return telemetry.AccountStateDeactivated
		}
		if !now.After(reactivateAt) {
			return telemetry.AccountStateCoolingDown
		}
		// The cooldown expired (pool.Next re-activates on now.After(reactivateAt)):
		// the next pick re-activates this account lazily, so the pool already
		// treats it as usable. Fall through to the proxy-backoff check, which
		// the next pick applies to a re-activated account as well.
	}
	if backoff.After(now) {
		return telemetry.AccountStateProxyBackoff
	}
	return telemetry.AccountStateActive
}

// recordRequest records one HTTP attempt.
func (m *clientMetrics) recordRequest(endpoint string, d time.Duration, outcome string) {
	if m == nil {
		return
	}
	m.t.RecordRequest(endpoint, d, outcome)
}

// recordFreshness records the age of the newest tweet in a successful timeline
// response. See docs/metrics.md for the semantics.
func (m *clientMetrics) recordFreshness(endpoint string, tweets []*Tweet) {
	if m == nil {
		return
	}
	var newest time.Time
	for _, t := range tweets {
		if t == nil || t.Promoted {
			continue
		}
		ts, err := SnowflakeTime(t.ID)
		if err != nil {
			continue
		}
		if ts.After(newest) {
			newest = ts
		}
	}
	if newest.IsZero() {
		return
	}
	age := m.now().Sub(newest).Seconds()
	if age < 0 {
		age = 0 // local clock behind X's: clamp rather than record a negative age
	}
	m.t.RecordFreshness(endpoint, age)
}

// recordPoolWait records the total time one call spent inside
// nextAccountWithWait actually waiting (sleeping for a usable account), by
// operation and wait result. Calls that never waited record nothing.
func (m *clientMetrics) recordPoolWait(endpoint string, d time.Duration, result string) {
	if m == nil {
		return
	}
	m.t.RecordPoolWait(endpoint, d, result)
}

// recordRateLimit records what one response said about its endpoint's window:
// remaining and limit, each only when the response carried a parseable header.
func (m *clientMetrics) recordRateLimit(endpoint string, obs rateLimitObs) {
	if m == nil {
		return
	}
	m.t.RecordRateLimit(endpoint, obs.remaining, obs.limit)
}

// parseOption returns the parse option that reports the parser's drops and
// snowflake-dated tweets under endpoint; a nil m yields an option that records
// nothing.
func (m *clientMetrics) parseOption(endpoint string) parse.Option {
	if m == nil {
		return nil
	}
	return parse.WithObserver(parse.Observer{
		Drop:              func(reason string) { m.t.RecordParseDrop(endpoint, reason) },
		CreatedAtFallback: func() { m.t.RecordCreatedAtFallback(endpoint) },
	})
}

// recordPagination records one finished paginated read: pages requested and the
// reason it stopped. See docs/metrics.md.
func (m *clientMetrics) recordPagination(endpoint string, pages int, reason string) {
	if m == nil {
		return
	}
	m.t.RecordPagination(endpoint, pages, reason)
}

// recordHold counts one proactive hold: an endpoint taken out of rotation on an
// account because a response showed its window spent.
func (m *clientMetrics) recordHold(endpoint string) {
	if m == nil {
		return
	}
	m.t.RecordHold(endpoint)
}

// instruments returns the telemetry handle the queryId refresher reports to;
// nil (valid, records nothing) when m is nil.
func (m *clientMetrics) instruments() *telemetry.Metrics {
	if m == nil {
		return nil
	}
	return m.t
}

func (m *clientMetrics) recordRelogin(outcome string) {
	if m == nil {
		return
	}
	m.t.RecordRelogin(outcome)
}

func (m *clientMetrics) recordProxyClientFailure() {
	if m == nil {
		return
	}
	m.t.RecordProxyClientFailure()
}

// recordXtidFailure counts one request whose x-client-transaction-id could not be generated.
func (m *clientMetrics) recordXtidFailure() {
	if m == nil {
		return
	}
	m.t.RecordXtidFailure()
}

func (m *clientMetrics) recordXtidRefresh(result string) {
	if m == nil {
		return
	}
	m.t.RecordXtidRefresh(result)
}

func (m *clientMetrics) recordXtidRetry(result string) {
	if m == nil {
		return
	}
	m.t.RecordXtidRetry(result)
}

func (m *clientMetrics) recordAutomatedSharedSuspect() {
	if m == nil {
		return
	}
	m.t.RecordAutomatedSharedSuspect()
}

func (m *clientMetrics) recordProxyFailure() {
	if m == nil {
		return
	}
	m.t.RecordProxyFailure()
}

// twitterEpochMs is the Twitter snowflake epoch (2010-11-04T01:42:54.657Z).
const twitterEpochMs = parse.TwitterEpochMs

// attemptOutcome classifies (proxied: the attempt went through a per-account
// proxy; only then can a transport failure be attributed to the proxy, the same
// gate attributeTransportError uses for proxy.failures) one HTTP attempt into a bounded twitter.outcome
// value using the same classifier the retry loop uses (classifyError via
// newAPIError), so the enum cannot drift from the real error taxonomy.
func attemptOutcome(status int, body []byte, hdrs map[string]string, err error, proxied bool) string {
	if err != nil {
		if proxied && isProxyError(err) {
			return telemetry.OutcomeProxy
		}
		return telemetry.OutcomeTransport
	}
	ae := newAPIError(status, body, hdrs)
	// A 404 keeps its historical not_found label regardless of the errEndpoint
	// classification the retry loop now gives it. The label is therefore no
	// longer the raw 404 rate: it also counts errors-only 2xx answers carrying
	// a deterministic-miss marker (errNotFound, below), so a rate keyed on
	// twitter.outcome=not_found mixes dead routes with absent resources.
	// GraphQL-shaped 400s — the other endpoint-fault source — take the new
	// "endpoint" value.
	if ae.Class == errEndpoint && status == 404 {
		return telemetry.OutcomeNotFound
	}
	if ae.Class != errNone {
		return outcomeForClass(ae.Class)
	}
	// An errors-only 2xx is a failed call wearing "ok": classifyError leaves
	// codes outside its known list at errNone, so without this probe the
	// metric records the silent failure as a healthy request. Report the
	// same terminal class the retry loop returns for this shape — a
	// deterministic miss is not_found, an unrecognised answer is unexpected
	// (an errors-only body is never an endpoint fault: the errors[] envelope
	// proves the request shape executed).
	if status >= 200 && status < 300 && errorsOnly(body) {
		return outcomeForClass(errorsOnlyClass(body))
	}
	switch {
	case status >= 200 && status < 300:
		return telemetry.OutcomeOK
	case status == 401:
		return telemetry.OutcomeAuth
	}
	return telemetry.OutcomeOther
}

// outcomeForClass maps the typed error classification to an outcome value.
// errClassCount (errors.go) plus TestOutcomeForClass_CoversEveryClass make a
// new class without a mapping fail CI.
func outcomeForClass(c errorClass) string {
	switch c {
	case errNone:
		return telemetry.OutcomeOK
	case errBanned:
		return telemetry.OutcomeBanned
	case errRateLimited:
		return telemetry.OutcomeRateLimited
	case errSuspended:
		return telemetry.OutcomeSuspended
	case errLocked:
		return telemetry.OutcomeLocked
	case errCSRF:
		return telemetry.OutcomeCSRF
	case errAuthExpired, errNotAuthorized:
		return telemetry.OutcomeAuth
	case errBlocked:
		return telemetry.OutcomeBlocked
	case errInternal:
		return telemetry.OutcomeInternal
	case errForbidden:
		return telemetry.OutcomeForbidden
	case errEndpoint:
		return telemetry.OutcomeEndpoint
	case errOverloaded:
		return telemetry.OutcomeOverloaded
	case errBadRequest:
		return telemetry.OutcomeBadRequest
	case errNotFound:
		return telemetry.OutcomeNotFound
	case errUnexpected:
		return telemetry.OutcomeUnexpected
	case errAutomated:
		return telemetry.OutcomeAutomated
	}
	return telemetry.OutcomeOther
}
