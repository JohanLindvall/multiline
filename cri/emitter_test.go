// SPDX-License-Identifier: MIT

package cri

import (
	"context"
	"testing"
	"time"

	"github.com/JohanLindvall/multiline"
	"github.com/stretchr/testify/assert"
)

const (
	rawP1 = "2024-01-01T10:00:00.000000001Z stdout P AAAA" // 44 bytes
	rawP2 = "2024-01-01T10:00:00.000000002Z stdout P BBBB"
	rawP3 = "2024-01-01T10:00:00.000000003Z stdout P CCCC"
	rawF3 = "2024-01-01T10:00:00.000000003Z stdout F CCCC"
)

// fragmentTime is the timestamp of the n'th raw line above.
func fragmentTime(n int) time.Time {
	return time.Date(2024, 1, 1, 10, 0, 0, n, time.UTC)
}

// collect feeds raws through a NewWithEmitter stage under key, each with its
// index as data, stops it and returns everything it emitted.
func collect(t *testing.T, key string, raws []string, opts ...multiline.Option) []Entry[int] {
	t.Helper()
	var got []Entry[int]
	a := NewWithEmitter(func(_ context.Context, e Entry[int]) error {
		got = append(got, e)
		return nil
	}, opts...)
	ctx := context.Background()
	for i, raw := range raws {
		assert.NoError(t, a.Add(ctx, key, raw, i))
	}
	assert.NoError(t, a.Stop(ctx))
	return got
}

// TestEmitterClosedRun verifies that a run closed by its "F" line is flagged
// exactly when a cap cost it text, whichever cap it was.
func TestEmitterClosedRun(t *testing.T) {
	run := []string{rawP1, rawP2, rawF3}
	for _, tc := range []struct {
		name      string
		opts      []multiline.Option
		line      string
		truncated bool
	}{
		{"no caps", nil, "AAAABBBBCCCC", false},
		{"exactly at max lines", []multiline.Option{multiline.WithMaxLines(3)}, "AAAABBBBCCCC", false},
		{"over max lines", []multiline.Option{multiline.WithMaxLines(2)}, "AAAABBBB", true},
		{"only first fragment kept", []multiline.Option{multiline.WithMaxLines(1)}, "AAAA", true},
		// Three raw lines of 44 bytes and two separators.
		{"exactly at max bytes", []multiline.Option{multiline.WithMaxBytes(134)}, "AAAABBBBCCCC", false},
		{"cut in closing fragment", []multiline.Option{multiline.WithMaxBytes(133)}, "AAAABBBBCCC", true},
		{"cut in first fragment", []multiline.Option{multiline.WithMaxBytes(42)}, "AA", true},
		{"cut in CRI prefix", []multiline.Option{multiline.WithMaxBytes(60)}, "AAAA", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, []Entry[int]{
				{Key: "c1/stdout", Line: tc.line, When: fragmentTime(1), Data: 0, Truncated: tc.truncated},
			}, collect(t, "c1", run, tc.opts...))
		})
	}
}

// TestEmitterDanglingRun verifies the flag on a run flushed without its
// closing "F" line: its fragments arrive one by one, and only the last one
// kept is flagged, because that is where text went missing.
func TestEmitterDanglingRun(t *testing.T) {
	run := []string{rawP1, rawP2, rawP3}
	first := Entry[int]{Key: "c1/stdout", Line: "AAAA", When: fragmentTime(1), Data: 0}
	second := func(line string, truncated bool) Entry[int] {
		return Entry[int]{Key: "c1/stdout", Line: line, When: fragmentTime(2), Data: 1, Truncated: truncated}
	}
	third := Entry[int]{Key: "c1/stdout", Line: "CCCC", When: fragmentTime(3), Data: 2}

	assert.Equal(t, []Entry[int]{first, second("BBBB", false), third},
		collect(t, "c1", run), "no caps")
	assert.Equal(t, []Entry[int]{first, second("BBBB", true)},
		collect(t, "c1", run, multiline.WithMaxLines(2)), "third fragment dropped by max lines")
	assert.Equal(t, []Entry[int]{first, second("BB", true)},
		collect(t, "c1", run, multiline.WithMaxBytes(87)), "second fragment cut by max bytes")
}

// TestEmitterEvictedRunIsNotTruncated verifies that the caps on tracked
// streams only split a run: every byte is handed on, so nothing is flagged.
func TestEmitterEvictedRunIsNotTruncated(t *testing.T) {
	const other = "2024-01-01T10:00:00.000000002Z stderr P EEEE"
	assert.Equal(t, []Entry[int]{
		{Key: "c1/stdout", Line: "AAAA", When: fragmentTime(1), Data: 0},
		{Key: "c1/stdout", Line: "CCCC", When: fragmentTime(3), Data: 2},
		{Key: "c1/stderr", Line: "EEEE", When: fragmentTime(2), Data: 1},
	}, collect(t, "c1", []string{rawP1, other, rawF3}, multiline.WithMaxGroups(1)))
}

// TestEmitterUnbuffered verifies the lines that never enter the fragment
// buffer. No cap applies to them, so they arrive whole and unflagged.
func TestEmitterUnbuffered(t *testing.T) {
	caps := []multiline.Option{multiline.WithMaxLines(1), multiline.WithMaxBytes(2)}

	assert.Equal(t, []Entry[int]{
		{Key: "c1/stdout", Line: "CCCC", When: fragmentTime(3), Data: 0},
		{Key: "c1", Line: "plain application line", Data: 1},
	}, collect(t, "c1", []string{rawF3, "plain application line"}, caps...),
		"full line and non-CRI line")

	assert.Equal(t, []Entry[int]{
		{Line: "AAAA", When: fragmentTime(1), Data: 0},
		{Line: "CCCC", When: fragmentTime(3), Data: 1},
	}, collect(t, "", []string{rawP1, rawF3}, caps...), "empty key")
}

// TestNewReceivesCutLines verifies that New still hands a cut line to a Next
// stage, which has no flag to read.
func TestNewReceivesCutLines(t *testing.T) {
	a, got := pipeline(t, multiline.WithMaxLines(2))
	ctx := context.Background()
	for i, raw := range []string{rawP1, rawP2, rawF3, "plain"} {
		assert.NoError(t, a.Add(ctx, "c1", raw, i))
	}
	assert.Equal(t, []received{
		{"c1/stdout", "AAAABBBB", fragmentTime(1), 0},
		{"c1", "plain", time.Time{}, 3},
	}, *got)
}
