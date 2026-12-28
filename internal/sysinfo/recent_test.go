package sysinfo

import (
	"context"
	"testing"
	"time"
)

func TestRecent(t *testing.T) {
	c := NewCollector()
	if n := len(c.Recent()); n != 0 {
		t.Fatalf("%d readings before the first second", n)
	}
	old := time.Now().Add(-time.Hour)
	for range recentSize {
		c.recent = append(c.recent, Stats{Timestamp: old})
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2500*time.Millisecond)
	defer cancel()
	c.Run(ctx)
	r := c.Recent()
	if len(r) != recentSize || !r[len(r)-3].Timestamp.Equal(old) || !r[len(r)-1].Timestamp.After(r[len(r)-2].Timestamp) {
		t.Fatalf("the window must slide: %d readings, last ones %v", len(r), r[len(r)-3:])
	}
}
