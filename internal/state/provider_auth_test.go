package state

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRecordProviderAuth(t *testing.T) {
	rs := &RuntimeState{}
	rs.RecordProviderAuth(StageFeatureDev, "", "fp", "", "", nil)
	if rs.StageProviderAuth != nil {
		t.Fatal("an empty auth and reason was recorded")
	}
	// A withheld key (#4225) is recorded by its reason alone.
	rs.RecordProviderAuth(StageFeatureDev, "", "", "adapter_not_opted_in", "anthropic", nil)
	if got := rs.StageProviderAuth["feature-dev"]; got.Auth != "" || got.Reason != "adapter_not_opted_in" {
		t.Fatalf("withheld stage record = %+v", got)
	}
	rs.RecordProviderAuth(StageFeatureDev, "stored_key", "abc123", "", "", nil)
	rs.RecordProviderAuth(StageFeatureDev, "fallback_subscription", "abc123", "cap_reached", "", nil)
	snap := rs.Snapshot()
	if got := snap.StageProviderAuth["feature-dev"]; got.Auth != "fallback_subscription" || got.Reason != "cap_reached" {
		t.Fatalf("latest outcome not kept: %+v", got)
	}
	rs.RecordProviderAuth(StageFeatureValidate, "stored_key", "abc123", "", "", nil)
	if _, shared := snap.StageProviderAuth["feature-validate"]; shared {
		t.Fatal("the snapshot shares its map with the live state")
	}

	var d V2StageDetail
	snap.StageProviderAuth["feature-dev"].apply(&d)
	out, _ := json.Marshal(d)
	for _, want := range []string{`"provider_auth":"fallback_subscription"`, `"provider_key_fingerprint":"abc123"`, `"provider_key_reason":"cap_reached"`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("stage detail JSON lacks %s: %s", want, out)
		}
	}
	var empty V2StageDetail
	StageProviderAuth{}.apply(&empty)
	if out, _ := json.Marshal(empty); strings.Contains(string(out), "provider_") {
		t.Errorf("zero value wrote provider keys: %s", out)
	}
}

func TestRecordProviderAuth_ProviderAndScope(t *testing.T) {
	rs := &RuntimeState{}
	scope := []string{"acme/web", "acme/docs"}
	rs.RecordProviderAuth(StageFeatureDev, "stored_key", "abc123", "", "anthropic", scope)
	scope[0] = "mutated"
	got, ok := rs.ProviderAuthFor(StageFeatureDev)
	if !ok || got.Provider != "anthropic" || len(got.ScopeRepos) != 2 || got.ScopeRepos[0] != "acme/web" {
		t.Fatalf("ProviderAuthFor = %+v, %v", got, ok)
	}
	if _, ok := rs.ProviderAuthFor(StageFeatureValidate); ok {
		t.Fatal("unrecorded stage reported")
	}
	got.ScopeRepos[0] = "mutated"
	rs.Snapshot().StageProviderAuth["feature-dev"].ScopeRepos[0] = "mutated"
	if again, _ := rs.ProviderAuthFor(StageFeatureDev); again.ScopeRepos[0] != "acme/web" {
		t.Fatalf("a returned scope shares its slice with the live state: %v", again.ScopeRepos)
	}
	out, _ := json.Marshal(rs.Snapshot().StageProviderAuth)
	var back map[string]StageProviderAuth
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	if b := back["feature-dev"]; b.Provider != "anthropic" || len(b.ScopeRepos) != 2 {
		t.Fatalf("round trip lost fields: %s", out)
	}
	if !strings.Contains(string(out), `"scopeRepos":["acme/web","acme/docs"]`) {
		t.Fatalf("scopeRepos not serialised: %s", out)
	}
}
