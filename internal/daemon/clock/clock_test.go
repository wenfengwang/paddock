// SPDX-License-Identifier: AGPL-3.0-only

package clock

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestFake(t *testing.T) {
	c := NewFake(time.Unix(0, 0))
	var fired []int
	c.AfterFunc(2*time.Second, func() { fired = append(fired, 2) })
	c.AfterFunc(time.Second, func() {
		fired = append(fired, 1)
		c.AfterFunc(500*time.Millisecond, func() { fired = append(fired, 3) })
	})
	stopped := c.AfterFunc(time.Second, func() { fired = append(fired, 9) })
	if !stopped.Stop() {
		t.Fatal("Stop")
	}
	c.Advance(3 * time.Second)
	if !slices.Equal(fired, []int{1, 3, 2}) || c.Now() != time.Unix(3, 0) || c.Pending() != 0 {
		t.Fatalf("fired %v at %v", fired, c.Now())
	}
}

func TestWaiting(t *testing.T) {
	c := NewFake(time.Unix(0, 0))
	pending := func(n int) {
		for c.Pending() != n {
			time.Sleep(time.Millisecond)
		}
	}
	ctx, cancel := WithTimeout(context.Background(), c, 2*time.Second)
	defer cancel()
	slept := make(chan bool)
	go func() { slept <- Sleep(ctx, c, time.Second) }()
	pending(2)
	c.Advance(time.Second)
	if !<-slept || ctx.Err() != nil {
		t.Fatal("a sleep within the time")
	}
	c.AfterFunc(time.Hour, func() {})
	go func() { slept <- Sleep(ctx, c, time.Minute) }()
	pending(3)
	c.Advance(time.Second)
	if <-slept || ctx.Err() == nil {
		t.Fatal("a sleep past the time")
	}
	ctx, cancel = WithTimeout(context.Background(), c, time.Second)
	cancel()
	if ctx.Err() == nil || c.Pending() != 1 {
		t.Fatalf("cancelled: %v, %d timers", ctx.Err(), c.Pending())
	}
}
