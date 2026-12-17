package gates

import (
	"context"
	"testing"
	"time"
)

func TestStageStart_RoundTrip(t *testing.T) {
	if _, ok := StageStart(context.Background()); ok {
		t.Fatal("StageStart on a bare context reported a start")
	}
	if _, ok := StageStart(WithStageStart(context.Background(), time.Time{})); ok {
		t.Fatal("a zero start must read as absent")
	}
	want := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	got, ok := StageStart(WithStageStart(context.Background(), want))
	if !ok || !got.Equal(want) {
		t.Fatalf("StageStart = %v, %v; want %v, true", got, ok, want)
	}
}

func TestStageStartFingerprint_RoundTrip(t *testing.T) {
	if _, ok := StageStartFingerprint(context.Background()); ok {
		t.Error("unset context reported a fingerprint")
	}
	if _, ok := StageStartFingerprint(WithStageStartFingerprint(context.Background(), "")); ok {
		t.Error("empty fingerprint reported ok")
	}
	got, ok := StageStartFingerprint(WithStageStartFingerprint(context.Background(), "abc123"))
	if !ok || got != "abc123" {
		t.Errorf("got %q/%v, want abc123/true", got, ok)
	}
}
