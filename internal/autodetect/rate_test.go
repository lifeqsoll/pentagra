package autodetect

import (
	"context"
	"testing"
	"time"
)

func TestIntervalPacerBoundsRequestRate(t *testing.T) {
	pacer := &IntervalPacer{Interval: 20 * time.Millisecond}
	start := time.Now()
	if err := pacer.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := pacer.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 15*time.Millisecond {
		t.Fatalf("pacer allowed calls too close together: %v", elapsed)
	}
}

func TestIntervalPacerStopsWhenContextIsCanceled(t *testing.T) {
	pacer := &IntervalPacer{Interval: time.Second}
	if err := pacer.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := pacer.Wait(ctx); err == nil {
		t.Fatal("pacer ignored canceled context")
	}
}
