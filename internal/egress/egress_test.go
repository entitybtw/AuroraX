package egress

import (
	"net"
	"net/url"
	"reflect"
	"testing"
	"time"
)

func ip(s string) net.IP { return net.ParseIP(s) }

func TestRoundRobinRotates(t *testing.T) {
	r := NewRegistry()
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "a", LocalAddr: ip("10.0.0.1")},
		{Name: "b", LocalAddr: ip("10.0.0.2")},
		{Name: "c", LocalAddr: ip("10.0.0.3")},
	})

	var got []string
	for i := 0; i < 6; i++ {
		c, ok := r.Pick("zen", nil)
		if !ok {
			t.Fatal("Pick failed")
		}
		got = append(got, c.Name)
	}
	want := []string{"a", "b", "c", "a", "b", "c"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// A retry must move to a different exit instead of hammering the same one.
func TestPickSkipsAlreadyTriedCandidates(t *testing.T) {
	r := NewRegistry()
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "a", LocalAddr: ip("10.0.0.1")},
		{Name: "b", LocalAddr: ip("10.0.0.2")},
	})

	exclude := map[string]struct{}{"a": {}}
	c, ok := r.Pick("zen", exclude)
	if !ok || c.Name != "b" {
		t.Fatalf("Pick = %+v ok=%v, want b", c, ok)
	}

	// Once everything has been tried we fall back instead of failing.
	exclude = map[string]struct{}{"a": {}, "b": {}}
	if _, ok := r.Pick("zen", exclude); !ok {
		t.Fatal("expected a fallback candidate when all are excluded")
	}
}

func TestReportCoolsDownFailingCandidate(t *testing.T) {
	r := NewRegistry()
	now := time.Now()
	r.now = func() time.Time { return now }
	r.SetCore("zen", StrategyFirst, []Candidate{
		{Name: "a", LocalAddr: ip("10.0.0.1")},
		{Name: "b", LocalAddr: ip("10.0.0.2")},
	})

	for i := 0; i < badAfter; i++ {
		r.Report("zen", Candidate{Name: "a"}, OutcomeFailed, "")
	}
	if r.Healthy("zen", "a") {
		t.Fatal("a should be cooling down after repeated failures")
	}

	// "a" is skipped, so the first-strategy provider falls back to "b".
	c, _ := r.Pick("zen", nil)
	if c.Name != "b" {
		t.Fatalf("Pick = %q, want b while a is down", c.Name)
	}

	// A success re-arms it immediately.
	r.Report("zen", Candidate{Name: "a"}, OutcomeOK, "")
	if !r.Healthy("zen", "a") {
		t.Fatal("a should be healthy again after a success")
	}
}

func TestExtensionSourceMergesIntoPool(t *testing.T) {
	r := NewRegistry()
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "ip1", LocalAddr: ip("10.0.0.1")},
	})
	proxy, _ := url.Parse("socks5://127.0.0.1:1080")
	r.SetExtensionSource(func(provider string) []Candidate {
		if provider != "zen" {
			return nil
		}
		return []Candidate{{Name: "vpn-node-1", ProxyURL: proxy, Tier: TierFallback}}
	})

	// The extension's endpoint is part of the pool, but only after the
	// preferred tier has been demoted by a rate limit.
	c, ok := r.Pick("zen", nil)
	if !ok || c.Name != "ip1" {
		t.Fatalf("Pick = %+v ok=%v, want ip1", c, ok)
	}
	r.Report("zen", c, OutcomeLimited, "")

	c, ok = r.Pick("zen", nil)
	if !ok || c.Name != "vpn-node-1" {
		t.Fatalf("Pick = %+v ok=%v, want the extension's endpoint", c, ok)
	}
	if c.Tier == TierPreferred {
		t.Fatalf("tier = %d, want the fallback tier", c.Tier)
	}

	// An unrelated provider must not see the extension's candidates.
	if got := r.Candidates("other"); len(got) != 0 {
		t.Fatalf("other provider candidates = %v, want none", got)
	}
}

// A rate limit belongs to the address that hit it, so one spent address must
// not take its neighbours out of rotation: the upstream meters its free tier
// per source address, and every address has its own quota.
func TestRateLimitCoolsDownOnlyTheAddressThatHitIt(t *testing.T) {
	r := NewRegistry()
	now := time.Now()
	r.now = func() time.Time { return now }
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "ip1", LocalAddr: ip("10.0.0.1")},
		{Name: "ip2", LocalAddr: ip("10.0.0.2")},
	})
	proxy, _ := url.Parse("socks5://127.0.0.1:1080")
	r.SetExtensionSource(func(string) []Candidate {
		return []Candidate{{Name: "vpn1", ProxyURL: proxy, Tier: TierFallback}}
	})

	spent, _ := r.Pick("zen", nil)
	r.Report("zen", spent, OutcomeLimited, "")

	// The other address of the same tier keeps serving, and the fallback
	// tier is not needed yet.
	for i := 0; i < 4; i++ {
		c, _ := r.Pick("zen", nil)
		if c.Name == "vpn1" {
			t.Fatalf("Pick = %v, must stay in the preferred tier", c.Name)
		}
		if c.Name == spent.Name {
			t.Fatalf("Pick = %v, the rate-limited address must cool down", c.Name)
		}
	}

	// Once the window closes the address is used again.
	now = now.Add(limitedExitCoolDown + time.Second)
	c, _ := r.Pick("zen", nil)
	if c.Name != spent.Name && c.Name == "vpn1" {
		t.Fatalf("Pick = %v, want the preferred tier after the window", c.Name)
	}
}

// The tier as a whole gives way only when every one of its addresses is
// rate-limited: that is the point where another address of the same tier
// cannot help and the fallback tier has to take over.
func TestTierGivesWayOnlyWhenEveryAddressIsRateLimited(t *testing.T) {
	r := NewRegistry()
	now := time.Now()
	r.now = func() time.Time { return now }
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "ip1", LocalAddr: ip("10.0.0.1")},
		{Name: "ip2", LocalAddr: ip("10.0.0.2")},
	})
	proxy, _ := url.Parse("socks5://127.0.0.1:1080")
	r.SetExtensionSource(func(string) []Candidate {
		return []Candidate{{Name: "vpn1", ProxyURL: proxy, Tier: TierFallback}}
	})

	first, _ := r.Pick("zen", nil)
	r.Report("zen", first, OutcomeLimited, "")

	second, _ := r.Pick("zen", nil)
	if second.Name == "vpn1" {
		t.Fatalf("Pick = %v, want the second address of the tier", second.Name)
	}
	r.Report("zen", second, OutcomeLimited, "")

	// Both addresses of the tier are spent now, so the fallback takes over.
	c, _ := r.Pick("zen", nil)
	if c.Name != "vpn1" {
		t.Fatalf("Pick = %v, want the fallback tier once the tier is spent", c.Name)
	}
}

// A rate limit must not be reported as a success: the address is spent, and
// the next request has to go somewhere else.
func TestRateLimitedAddressIsNotPickedAgain(t *testing.T) {
	r := NewRegistry()
	now := time.Now()
	r.now = func() time.Time { return now }
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "ip1", LocalAddr: ip("10.0.0.1")},
		{Name: "ip2", LocalAddr: ip("10.0.0.2")},
	})

	c, _ := r.Pick("zen", nil)
	r.Report("zen", c, OutcomeLimited, "")

	if r.Healthy("zen", c.Name) {
		t.Fatal("a rate-limited address must not be reported healthy")
	}
	if !r.Healthy("zen", "ip2") {
		t.Fatal("the untouched address must stay healthy")
	}
}

// HasAlternative tells a retryable rate limit apart from a dead end: it
// reports another exit while one is left, and stops once all of them were
// used during the request.
func TestHasAlternativeFollowsTheTriedSet(t *testing.T) {
	r := NewRegistry()
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "ip1", LocalAddr: ip("10.0.0.1")},
		{Name: "ip2", LocalAddr: ip("10.0.0.2")},
	})

	tried := map[string]struct{}{}
	if !r.HasAlternative("zen", tried) {
		t.Fatal("HasAlternative = false, want an untried exit to exist")
	}
	tried["ip1"] = struct{}{}
	if !r.HasAlternative("zen", tried) {
		t.Fatal("HasAlternative = false, want ip2 to still be available")
	}
	tried["ip2"] = struct{}{}
	if r.HasAlternative("zen", tried) {
		t.Fatal("HasAlternative = true, want no exit left")
	}
}

// A rate-limited address is not an alternative either: the retry has to land
// on an address that still has quota. Once every address of the pool is
// spent there is nowhere left to fail over to, and the 429 has to reach the
// caller.
func TestHasAlternativeSkipsRateLimitedExits(t *testing.T) {
	r := NewRegistry()
	now := time.Now()
	r.now = func() time.Time { return now }
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "ip1", LocalAddr: ip("10.0.0.1")},
		{Name: "ip2", LocalAddr: ip("10.0.0.2")},
	})

	// One address spent: the other one is still a valid failover.
	r.Report("zen", Candidate{Name: "ip1"}, OutcomeLimited, "")
	if !r.HasAlternative("zen", map[string]struct{}{}) {
		t.Fatal("HasAlternative = false, want the untouched address")
	}

	// Both spent: there is nowhere left to fail over to.
	r.Report("zen", Candidate{Name: "ip2"}, OutcomeLimited, "")
	if r.HasAlternative("zen", map[string]struct{}{}) {
		t.Fatal("HasAlternative = true, want no address left with quota")
	}
}

func TestSetCoreKeepsHealthAcrossReload(t *testing.T) {
	r := NewRegistry()
	r.SetCore("zen", StrategyRoundRobin, []Candidate{{Name: "a"}, {Name: "b"}})
	r.Report("zen", Candidate{Name: "a"}, OutcomeFailed, "")
	r.Report("zen", Candidate{Name: "a"}, OutcomeFailed, "")
	r.Report("zen", Candidate{Name: "a"}, OutcomeFailed, "")

	r.SetCore("zen", StrategyRoundRobin, []Candidate{{Name: "a"}, {Name: "b"}})
	if r.Healthy("zen", "a") {
		t.Fatal("cool-down should survive a config reload")
	}
}

func TestSplitList(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"zen", []string{"zen"}},
		{"zen, backup", []string{"zen", "backup"}},
		{"zen;backup\nops", []string{"zen", "backup", "ops"}},
		{`["zen","backup"]`, []string{"zen", "backup"}},
		{" , ", nil},
	}
	for _, c := range cases {
		if got := SplitList(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("SplitList(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestMatchTargets(t *testing.T) {
	cases := []struct {
		patterns []string
		names    []string
		want     bool
	}{
		{nil, []string{"zen"}, false},
		{[]string{"zen"}, []string{"zen"}, true},
		{[]string{"backup"}, []string{"zen"}, false},
		{[]string{"zen", "backup"}, []string{"ops"}, false},
		{[]string{"*"}, []string{"anything"}, true},
		{[]string{"zen-*"}, []string{"zen-main"}, true},
		{[]string{"ZEN"}, []string{"zen"}, true},
		{[]string{"mypool"}, []string{"zen", "mypool"}, true},
	}
	for _, c := range cases {
		if got := MatchTargets(c.patterns, c.names...); got != c.want {
			t.Errorf("MatchTargets(%v, %v) = %v, want %v", c.patterns, c.names, got, c.want)
		}
	}
}

func TestParseStrategyDefaultsToRoundRobin(t *testing.T) {
	for in, want := range map[string]Strategy{
		"":              StrategyRoundRobin,
		"random":        StrategyRandom,
		"weighted":      StrategyWeighted,
		"first":         StrategyFirst,
		"nonsense":      StrategyRoundRobin,
		" ROUND_ROBIN ": StrategyRoundRobin,
		"round_robin":   StrategyRoundRobin,
	} {
		if got := ParseStrategy(in); got != want {
			t.Errorf("ParseStrategy(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPickFailsWhenNothingConfigured(t *testing.T) {
	r := NewRegistry()
	if _, ok := r.Pick("unknown", nil); ok {
		t.Fatal("expected no candidate for an unconfigured provider")
	}
	var nilReg *Registry
	if _, ok := nilReg.Pick("zen", nil); ok {
		t.Fatal("nil registry must not pick")
	}
}

// Local source addresses are the default: the extension's endpoints are only
// reached once the preferred tier stops answering.
func TestPreferredTierWinsWhileHealthy(t *testing.T) {
	r := NewRegistry()
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "ip1", LocalAddr: ip("10.0.0.1")},
		{Name: "ip2", LocalAddr: ip("10.0.0.2")},
	})
	proxy, _ := url.Parse("socks5://127.0.0.1:1080")
	r.SetExtensionSource(func(string) []Candidate {
		return []Candidate{{Name: "vpn1", ProxyURL: proxy, Tier: TierFallback}}
	})

	for i := 0; i < 6; i++ {
		c, ok := r.Pick("zen", nil)
		if !ok {
			t.Fatal("Pick failed")
		}
		if c.Tier != TierPreferred || c.Name == "vpn1" {
			t.Fatalf("Pick = %+v, want a local source address", c)
		}
	}
}

// A 429/403 demotes the whole preferred tier: the extension's endpoints take
// over, and direct egress returns by itself once the window closes.
func TestRateLimitedPreferredTierFallsBackToExtension(t *testing.T) {
	r := NewRegistry()
	now := time.Now()
	r.now = func() time.Time { return now }
	r.SetCore("zen", StrategyRoundRobin, []Candidate{{Name: "ip1", LocalAddr: ip("10.0.0.1")}})
	proxy, _ := url.Parse("socks5://127.0.0.1:1080")
	r.SetExtensionSource(func(string) []Candidate {
		return []Candidate{{Name: "vpn1", ProxyURL: proxy, Tier: TierFallback}}
	})

	c, _ := r.Pick("zen", nil)
	if c.Name != "ip1" {
		t.Fatalf("Pick = %q, want ip1 before any limit", c.Name)
	}
	r.Report("zen", c, OutcomeLimited, "")

	c, _ = r.Pick("zen", nil)
	if c.Name != "vpn1" || c.Tier == TierPreferred {
		t.Fatalf("after rate limit Pick = %+v, want the fallback tier", c)
	}

	// The window closes and the gateway probes the local address again.
	now = now.Add(limitedCoolDown + time.Second)
	c, _ = r.Pick("zen", nil)
	if c.Name != "ip1" {
		t.Fatalf("after cooldown Pick = %q, want ip1", c.Name)
	}
}

// A hard failure is the address's own fault, so the tier keeps serving with
// its remaining addresses instead of jumping straight to the fallback tier.
func TestHardFailureStaysInPreferredTier(t *testing.T) {
	r := NewRegistry()
	now := time.Now()
	r.now = func() time.Time { return now }
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "ip1", LocalAddr: ip("10.0.0.1")},
		{Name: "ip2", LocalAddr: ip("10.0.0.2")},
	})
	proxy, _ := url.Parse("socks5://127.0.0.1:1080")
	r.SetExtensionSource(func(string) []Candidate {
		return []Candidate{{Name: "vpn1", ProxyURL: proxy, Tier: TierFallback}}
	})

	bad, _ := r.Pick("zen", nil)
	for i := 0; i < badAfter; i++ {
		r.Report("zen", bad, OutcomeFailed, "")
	}

	for i := 0; i < 4; i++ {
		c, _ := r.Pick("zen", nil)
		if c.Name == "vpn1" {
			t.Fatalf("Pick = %v, must not fall back to the VPN tier", c.Name)
		}
	}
}

// An extension that asks for tier 0 joins the provider's own rotation
// immediately instead of waiting for the local addresses to fail.
func TestExtensionTierZeroJoinsPreferredRotation(t *testing.T) {
	r := NewRegistry()
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "ip1", LocalAddr: ip("10.0.0.1")},
		{Name: "ip2", LocalAddr: ip("10.0.0.2")},
	})
	proxy, _ := url.Parse("socks5://127.0.0.1:1080")
	r.SetExtensionSource(func(string) []Candidate {
		return []Candidate{{Name: "vpn1", ProxyURL: proxy, Tier: TierPreferred}}
	})

	seen := make(map[string]bool)
	for i := 0; i < 6; i++ {
		c, ok := r.Pick("zen", nil)
		if !ok {
			t.Fatal("Pick failed")
		}
		if c.Tier != TierPreferred {
			t.Fatalf("tier = %d, want the preferred tier", c.Tier)
		}
		seen[c.Name] = true
	}
	if len(seen) != 3 {
		t.Fatalf("picked %v, want ip1, ip2 and vpn1 all in rotation", seen)
	}
}

// Disabled exits stay reported (so the operator can see them) but are never
// selected.
func TestDisabledExitsAreHiddenFromPickButVisibleInStatus(t *testing.T) {
	r := NewRegistry()
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "ip1", LocalAddr: ip("10.0.0.1")},
		{Name: "ip2", LocalAddr: ip("10.0.0.2")},
	})
	r.SetDisabled("zen", []string{"ip2"})

	for i := 0; i < 6; i++ {
		c, ok := r.Pick("zen", nil)
		if !ok {
			t.Fatal("Pick failed")
		}
		if c.Name == "ip2" {
			t.Fatalf("Pick = %q, a disabled exit must not be selected", c.Name)
		}
	}
	if got := len(r.Candidates("zen")); got != 1 {
		t.Fatalf("Candidates = %d, want 1 selectable exit", got)
	}

	st, ok := r.Status("zen")
	if !ok {
		t.Fatal("Status reported no exits")
	}
	if len(st.Exits) != 2 {
		t.Fatalf("exits = %d, want both the enabled and the disabled one", len(st.Exits))
	}
	for _, exit := range st.Exits {
		if exit.Name != "ip2" {
			continue
		}
		if !exit.Disabled || exit.Available {
			t.Fatalf("ip2 status = %+v, want disabled and unavailable", exit)
		}
	}

	// Clearing the set re-enables everything.
	r.SetDisabled("zen", nil)
	if got := len(r.Candidates("zen")); got != 2 {
		t.Fatalf("Candidates after re-enable = %d, want 2", got)
	}
}

// The status panel shows why an exit last failed, not just that it did.
func TestStatusCarriesLastOutcomeAndError(t *testing.T) {
	r := NewRegistry()
	now := time.Now()
	r.now = func() time.Time { return now }
	r.SetCore("zen", StrategyFirst, []Candidate{{Name: "ip1", LocalAddr: ip("10.0.0.1")}})
	for i := 0; i < badAfter; i++ {
		r.Report("zen", Candidate{Name: "ip1", Tier: TierPreferred}, OutcomeFailed, "connection reset by peer")
	}

	st, ok := r.Status("zen")
	if !ok || len(st.Exits) != 1 {
		t.Fatalf("Status = %+v ok=%v, want one exit", st, ok)
	}
	exit := st.Exits[0]
	if exit.Requests != badAfter || exit.OK != 0 {
		t.Fatalf("counters = requests:%d ok:%d, want %d/0", exit.Requests, exit.OK, badAfter)
	}
	if exit.LastOutcome != "failed" {
		t.Fatalf("last outcome = %q, want failed", exit.LastOutcome)
	}
	if exit.LastError != "connection reset by peer" {
		t.Fatalf("last error = %q, want the reported detail", exit.LastError)
	}
	if exit.CooldownUntil == nil || !exit.CooldownUntil.After(now) {
		t.Fatalf("cooldown = %v, want a future deadline after repeated failures", exit.CooldownUntil)
	}

	if all := r.StatusAll(); len(all) != 1 || all[0].Provider != "zen" {
		t.Fatalf("StatusAll = %+v, want the zen provider", all)
	}
}

// An exclusive tier is picked ahead of the provider's own source addresses,
// and falls back to them once it is rate-limited.
func TestExclusiveTierPrecedesPreferred(t *testing.T) {
	r := NewRegistry()
	now := time.Now()
	r.now = func() time.Time { return now }
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "ip1", LocalAddr: ip("10.0.0.1")},
	})
	proxy, _ := url.Parse("socks5://127.0.0.1:1080")
	r.SetExtensionSource(func(string) []Candidate {
		return []Candidate{{Name: "vpn1", ProxyURL: proxy, Tier: TierExclusive}}
	})

	c, ok := r.Pick("zen", nil)
	if !ok || c.Name != "vpn1" || c.Tier != TierExclusive {
		t.Fatalf("Pick = %+v ok=%v, want the exclusive vpn exit", c, ok)
	}

	r.Report("zen", c, OutcomeLimited, "")
	c, _ = r.Pick("zen", nil)
	if c.Name != "ip1" {
		t.Fatalf("after a rate limit Pick = %+v, want the source address", c)
	}
}

// A per-day free quota answers with Retry-After set to the time left until it
// rolls over: hours, not seconds. The exit must stay out of rotation for that
// window instead of being probed again 45s later.
func TestRetryAfterWindowOutlivesDefaultCooldown(t *testing.T) {
	r := NewRegistry()
	now := time.Now()
	r.now = func() time.Time { return now }
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "ip1", LocalAddr: ip("10.0.0.1")},
		{Name: "ip2", LocalAddr: ip("10.0.0.2")},
	})

	first, _ := r.Pick("zen", nil)
	until := now.Add(4 * time.Hour)
	r.ReportRateLimit("zen", first, OutcomeLimited, "FreeUsageLimitError", until)

	// Well past the default 45s window but long before the announced one: the
	// spent address stays out and the neighbour keeps serving.
	now = now.Add(10 * time.Minute)
	for i := 0; i < 4; i++ {
		c, ok := r.Pick("zen", nil)
		if !ok {
			t.Fatal("Pick failed")
		}
		if c.Name == first.Name {
			t.Fatalf("spent address %q was picked again before Retry-After", c.Name)
		}
	}

	// After the announced window the address is a candidate again.
	now = until.Add(time.Second)
	seen := make(map[string]bool)
	for i := 0; i < 4; i++ {
		c, _ := r.Pick("zen", nil)
		seen[c.Name] = true
	}
	if !seen[first.Name] {
		t.Fatalf("address %q never came back after its Retry-After window", first.Name)
	}
}

// When every exit of a tier is spent for the same long window, the tier is
// demoted for that window too — otherwise the fallback tier would be retried
// once a minute for a quota that rolls tomorrow.
func TestRetryAfterWindowAppliesToSpentTier(t *testing.T) {
	r := NewRegistry()
	now := time.Now()
	r.now = func() time.Time { return now }
	r.SetCore("zen", StrategyRoundRobin, []Candidate{{Name: "ip1", LocalAddr: ip("10.0.0.1")}})
	proxy, _ := url.Parse("socks5://127.0.0.1:1080")
	r.SetExtensionSource(func(string) []Candidate {
		return []Candidate{{Name: "vpn1", ProxyURL: proxy, Tier: TierFallback}}
	})

	first, _ := r.Pick("zen", nil)
	until := now.Add(12 * time.Hour)
	r.ReportRateLimit("zen", first, OutcomeLimited, "", until)

	if r.HasAlternative("zen", map[string]struct{}{"ip1": {}}) == false {
		t.Fatal("the fallback tier must still be offered after a rate limit")
	}

	// The whole preferred tier is spent, so the fallback serves. Once the
	// fallback is spent too there is nothing left, and the request surfaces
	// the rate limit rather than retrying a spent exit.
	vpn, _ := r.Pick("zen", nil)
	r.ReportRateLimit("zen", vpn, OutcomeLimited, "", until)
	now = now.Add(time.Minute)
	st, _ := r.Status("zen")
	for _, exit := range st.Exits {
		if exit.Tier == TierPreferred && !exit.TierLimited {
			t.Fatalf("preferred tier should be marked limited for the full window: %+v", exit)
		}
	}
}

// An upstream that sends no retry window still gets the default cool-down.
func TestReportWithoutRetryAfterKeepsDefaultWindow(t *testing.T) {
	r := NewRegistry()
	now := time.Now()
	r.now = func() time.Time { return now }
	r.SetCore("zen", StrategyRoundRobin, []Candidate{{Name: "ip1", LocalAddr: ip("10.0.0.1")}})

	c, _ := r.Pick("zen", nil)
	r.Report("zen", c, OutcomeLimited, "")
	now = now.Add(limitedExitCoolDown - time.Second)
	st, _ := r.Status("zen")
	if len(st.Exits) != 1 || st.Exits[0].Available {
		t.Fatalf("exit should still be cooling down 1s before the default window: %+v", st.Exits)
	}
	now = now.Add(2 * time.Second)
	st, _ = r.Status("zen")
	if len(st.Exits) != 1 || !st.Exits[0].Available {
		t.Fatalf("exit should be available after the default window: %+v", st.Exits)
	}
}

// When nothing is available, the exit that last answered is reused instead of
// handing the request to a tunnel that never answered and would time out.
func TestFallbackReusesExitThatAnswered(t *testing.T) {
	now := time.Now()
	reg := NewRegistry()
	reg.now = func() time.Time { return now }
	reg.SetCore("p", StrategyRoundRobin, []Candidate{
		{Name: "ip:1", LocalAddr: net.ParseIP("127.0.0.1")},
		{Name: "ip:2", LocalAddr: net.ParseIP("127.0.0.2")},
	})

	// ip:1 answered and is now rate limited, ip:2 never answered.
	reg.ReportRateLimit("p", Candidate{Name: "ip:1"}, OutcomeLimited, "429", now.Add(6*time.Hour))
	for i := 0; i < 3; i++ {
		reg.Report("p", Candidate{Name: "ip:2"}, OutcomeFailed, "timeout")
	}

	got, ok := reg.Pick("p", nil)
	if !ok {
		t.Fatal("Pick returned no exit")
	}
	if got.Name != "ip:1" {
		t.Fatalf("picked %q, want the exit that answered instead of the dead one", got.Name)
	}
}

// A dead exit stays out of rotation rather than being picked on every walk.
func TestDeadExitStaysOutUntilCooldownPasses(t *testing.T) {
	now := time.Now()
	reg := NewRegistry()
	reg.now = func() time.Time { return now }
	reg.SetCore("p", StrategyRoundRobin, []Candidate{
		{Name: "ip:1", LocalAddr: net.ParseIP("127.0.0.1")},
		{Name: "ip:dead", LocalAddr: net.ParseIP("127.0.0.2")},
	})
	for i := 0; i < 3; i++ {
		reg.Report("p", Candidate{Name: "ip:dead"}, OutcomeFailed, "timeout")
	}
	for i := 0; i < 5; i++ {
		got, _ := reg.Pick("p", nil)
		if got.Name == "ip:dead" {
			t.Fatalf("dead exit picked while its cooldown runs")
		}
	}
}

// A proven exit is a cheaper bet than the next unknown tunnel: an untried
// address may accept the connection and never answer, and the caller pays that
// header deadline in full. Proven exits therefore lead, and the rotation among
// them is kept.
func TestPickPrefersAnExitThatAnswered(t *testing.T) {
	r := NewRegistry()
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "dead", LocalAddr: ip("10.0.0.1"), Tier: TierFallback},
		{Name: "proven", LocalAddr: ip("10.0.0.2"), Tier: TierFallback},
		{Name: "untried", LocalAddr: ip("10.0.0.3"), Tier: TierFallback},
	})
	// "dead" accepted a connection and failed to answer; "proven" answered.
	r.Report("zen", Candidate{Name: "proven", LocalAddr: ip("10.0.0.2"), Tier: TierFallback}, OutcomeOK, "")
	for i := 0; i < 3; i++ {
		r.Report("zen", Candidate{Name: "dead", LocalAddr: ip("10.0.0.1"), Tier: TierFallback}, OutcomeFailed, "timeout")
	}

	c, ok := r.Pick("zen", nil)
	if !ok {
		t.Fatal("Pick failed")
	}
	if c.Name != "proven" {
		t.Fatalf("Picked %q, want the exit that already answered", c.Name)
	}
}

// Several requests run concurrently against one registry. Selection reads the
// health bookkeeping that reporting writes, so a missing lock is a concurrent
// map access — which takes the whole gateway down, not just the request.
func TestPickAndReportRunConcurrently(t *testing.T) {
	r := NewRegistry()
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "a", LocalAddr: ip("10.0.0.1")},
		{Name: "b", LocalAddr: ip("10.0.0.2")},
		{Name: "c", LocalAddr: ip("10.0.0.3"), Tier: TierFallback},
	})

	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 200; j++ {
				c, ok := r.Pick("zen", nil)
				if !ok {
					continue
				}
				if j%3 == 0 {
					r.Report("zen", c, OutcomeOK, "")
					continue
				}
				r.Report("zen", c, OutcomeFailed, "boom")
			}
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
}

// A daily quota is not fixed by another address: the upstream says so for
// every exit with the same multi-hour window. The request that is going to be
// refused must be refused at once by the exit that already knows, instead of
// discovering a dead tunnel per attempt — while a rare probe still goes out in
// case an address with quota exists.
func TestPickAnswersAtOnceWhenTheQuotaIsSpent(t *testing.T) {
	r := NewRegistry()
	proven := Candidate{Name: "proven", LocalAddr: ip("10.0.0.1"), Tier: TierFallback}
	r.SetCore("zen", StrategyRoundRobin, []Candidate{
		{Name: "ip0", LocalAddr: ip("10.0.0.9")},
	})
	r.SetExtensionSource(func(string) []Candidate {
		return []Candidate{
			proven,
			{Name: "u1", LocalAddr: ip("10.0.0.2"), Tier: TierFallback},
			{Name: "u2", LocalAddr: ip("10.0.0.3"), Tier: TierFallback},
			{Name: "u3", LocalAddr: ip("10.0.0.4"), Tier: TierFallback},
		}
	})
	// The provider's own address is spent as well, so the fallback tier is all
	// that is left.
	r.ReportRateLimit("zen", Candidate{Name: "ip0", LocalAddr: ip("10.0.0.9")}, OutcomeLimited, "429 Too Many Requests", time.Now().Add(6*time.Hour))
	r.ReportRateLimit("zen", proven, OutcomeLimited, "429 Too Many Requests", time.Now().Add(6*time.Hour))

	answeredAtOnce := 0
	probed := 0
	for i := 0; i < quotaBlockedUnknownSkip; i++ {
		c, ok := r.Pick("zen", nil)
		if !ok {
			t.Fatal("Pick failed")
		}
		if c.Name == "proven" {
			answeredAtOnce++
			continue
		}
		probed++
	}
	if answeredAtOnce != quotaBlockedUnknownSkip-1 || probed != 1 {
		t.Fatalf("answered at once %d, probed %d; want %d and 1", answeredAtOnce, probed, quotaBlockedUnknownSkip-1)
	}
}

// An untried address of the provider's own tier is not a tunnel to be avoided:
// it answers in milliseconds when it has quota, so it is always tried.
func TestPickDoesNotShortCircuitWhileAnExitHasQuota(t *testing.T) {
	r := NewRegistry()
	spent := Candidate{Name: "spent", LocalAddr: ip("10.0.0.1")}
	r.SetCore("zen", StrategyRoundRobin, []Candidate{spent, {Name: "fresh", LocalAddr: ip("10.0.0.2")}})
	r.SetExtensionSource(func(string) []Candidate {
		return []Candidate{{Name: "u1", LocalAddr: ip("10.0.0.3"), Tier: TierFallback}}
	})
	r.ReportRateLimit("zen", spent, OutcomeLimited, "429 Too Many Requests", time.Now().Add(6*time.Hour))

	for i := 0; i < 4; i++ {
		c, ok := r.Pick("zen", nil)
		if !ok {
			t.Fatal("Pick failed")
		}
		if c.Name != "fresh" {
			t.Fatalf("Picked %q, want the address that still has quota", c.Name)
		}
	}
}

// A zero round-robin counter must not select cands[-1].
func TestSelectOneRoundRobinZeroCounter(t *testing.T) {
	cands := []Candidate{{Name: "a"}, {Name: "b"}}
	for i := 0; i < 4; i++ {
		if got := selectOne(cands, StrategyRoundRobin, 0); got.Name == "" {
			t.Fatalf("selectOne returned an empty candidate")
		}
	}
}
