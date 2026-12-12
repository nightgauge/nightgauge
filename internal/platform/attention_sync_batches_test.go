package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/nightgauge/nightgauge/internal/attention"
)

// A store whose cards add up to more than one sync body allows must go up in
// several bodies, each under the size bound, and every card must be mirrored.
// On 2026-12-11 732 cards failed every sweep with 413 because batches were
// bounded by count only.
func TestAttentionSync_SplitsBatchesBySize(t *testing.T) {
	var (
		mu     sync.Mutex
		bodies []int
		seen   = map[string]bool{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if len(raw) > 1<<20 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		var body attentionSyncBody
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		bodies = append(bodies, len(raw))
		for _, q := range body.Requests {
			seen[q.ID] = true
		}
		mu.Unlock()
		resp, _ := json.Marshal(map[string]any{"synced": len(body.Requests), "items": body.Requests, "rejected": []any{}})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(resp)
	}))
	defer srv.Close()

	big := strings.Repeat("x", 40<<10) // ~40 KiB per card: 60 cards is ~2.4 MiB
	var reqs []attention.DecisionRequest
	for i := 0; i < 60; i++ {
		r := sampleRequest(fmt.Sprintf("dr_01912d3e-7f4a-7b1e-8c2a-%012d", i), attention.StateOpen)
		r.Body = big
		reqs = append(reqs, r)
	}
	lister := &fakeLister{}
	lister.set(reqs)

	svc := NewAttentionSyncService(onlineClient(t, srv.URL))
	if err := svc.SyncAll(context.Background(), lister); err != nil {
		t.Fatalf("SyncAll: %v", err)
	}
	if len(bodies) < 3 {
		t.Fatalf("expected the dirty set split into at least 3 bodies, got %d", len(bodies))
	}
	for i, n := range bodies {
		if n > attentionSyncMaxBytes+1024 {
			t.Errorf("body %d is %d bytes, over the %d-byte bound", i, n, attentionSyncMaxBytes)
		}
	}
	if len(seen) != len(reqs) {
		t.Errorf("mirrored %d of %d cards", len(seen), len(reqs))
	}
}

func TestAttentionSyncBatches(t *testing.T) {
	mk := func(id string, bodyLen int) attention.DecisionRequest {
		r := sampleRequest(id, attention.StateOpen)
		r.Body = strings.Repeat("y", bodyLen)
		return r
	}
	reqs := []attention.DecisionRequest{mk("a", 10), mk("b", 10), mk("huge", 5000), mk("c", 10)}

	batches, oversized := attentionSyncBatches(reqs, 2, 4000)
	if len(oversized) != 1 || oversized[0] != "huge" {
		t.Fatalf("oversized = %v, want [huge]", oversized)
	}
	var ids [][]string
	for _, b := range batches {
		var row []string
		for _, r := range b {
			row = append(row, r.ID)
		}
		ids = append(ids, row)
	}
	if got := fmt.Sprint(ids); got != "[[a b] [c]]" {
		t.Errorf("batches = %s, want [[a b] [c]] (count bound 2, order kept, oversized left out)", got)
	}

	if b, o := attentionSyncBatches(nil, 500, attentionSyncMaxBytes); len(b) != 0 || len(o) != 0 {
		t.Errorf("empty input gave %v %v", b, o)
	}
}
