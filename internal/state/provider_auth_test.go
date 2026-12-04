package state

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRecordProviderAuth(t *testing.T) {
	rs := &RuntimeState{}
	rs.RecordProviderAuth(StageFeatureDev, "", "fp", "x")
	if rs.StageProviderAuth != nil {
		t.Fatal("an empty auth was recorded")
	}
	rs.RecordProviderAuth(StageFeatureDev, "stored_key", "abc123", "")
	rs.RecordProviderAuth(StageFeatureDev, "fallback_subscription", "abc123", "cap_reached")
	snap := rs.Snapshot()
	if got := snap.StageProviderAuth["feature-dev"]; got.Auth != "fallback_subscription" || got.Reason != "cap_reached" {
		t.Fatalf("latest outcome not kept: %+v", got)
	}
	rs.RecordProviderAuth(StageFeatureValidate, "stored_key", "abc123", "")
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
