package autodetect

import (
	"context"
	"sync"
	"time"
)

type IntervalPacer struct {
	Interval time.Duration
	Now      func() time.Time

	mu   sync.Mutex
	next time.Time
}

func (p *IntervalPacer) Wait(ctx context.Context) error {
	if p == nil || p.Interval <= 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	p.mu.Lock()
	current := now()
	start := current
	if p.next.After(start) {
		start = p.next
	}
	wait := start.Sub(current)
	p.next = start.Add(p.Interval)
	p.mu.Unlock()
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
