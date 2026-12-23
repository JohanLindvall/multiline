// SPDX-License-Identifier: MIT

package cri

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/JohanLindvall/multiline"
)

// FuzzRejoinConservation asserts the byte- and order-conservation property of
// the CRI stage: rejoining changes how content is packaged into lines, never
// what it is. For every key the next stage sees, the entries it received must
// split the content the input carried for that key exactly and in order —
// whether that content arrived as a closed fragment run, a dangling run
// flushed by Stop, or a non-CRI line passed through under the bare key.
//
// WithMaxLines and WithMaxBytes may shorten an entry, but only to a prefix,
// and Truncated must say so on exactly the entry that lost text. New must
// deliver the same lines as NewWithEmitter, caps or not.
func FuzzRejoinConservation(f *testing.F) {
	const dangling = "2024-01-01T10:00:00.000000001Z stdout P one \n" +
		"2024-01-01T10:00:00.000000002Z stdout P two\n" +
		"2024-01-01T10:00:00.000000003Z stdout P three"
	const closed = dangling + "\n2024-01-01T10:00:00.000000004Z stdout F four"
	for _, input := range []string{
		closed,
		dangling,
		"2024-01-01T10:00:00.000000001Z stdout P dangling \nplain line",
		"2024-01-01T10:00:00.000000001Z stdout P a\n" +
			"2024-01-01T10:00:00.000000002Z stderr P b\n" +
			"2024-01-01T10:00:00.000000003Z stdout F c\n" +
			"2024-01-01T10:00:00.000000004Z stderr F d",
		"2024-01-01T10:00:00.000000001Z stdout P whole\n" +
			"2024-01-01T10:00:00.000000002Z stdout F ",
		"2024-01-01T10:00:00.000000001Z stdout F \nnot cri at all\n",
		"",
	} {
		f.Add(input, uint8(0), uint8(0))
		f.Add(input, uint8(1), uint8(0))
		f.Add(input, uint8(2), uint8(0))
		f.Add(input, uint8(0), uint8(20))
		f.Add(input, uint8(0), uint8(88))
	}

	f.Fuzz(func(t *testing.T, input string, maxLines, maxBytes uint8) {
		maxLines %= 8 // 0 means unlimited, for both caps
		capped := maxLines > 0 || maxBytes > 0
		opts := []multiline.Option{
			multiline.WithMaxLines(int(maxLines)),
			multiline.WithMaxBytes(int(maxBytes)),
		}
		lines := strings.Split(input, "\n")

		// What each downstream key was fed, derived straight from Parse rather
		// than from the stage under test.
		type source struct {
			index   int
			content string
		}
		fed := map[string][]source{}
		for i, raw := range lines {
			if l, ok := Parse(raw); ok {
				key := "c1/" + l.Stream
				fed[key] = append(fed[key], source{i, l.Content})
			} else {
				fed["c1"] = append(fed["c1"], source{i, raw})
			}
		}

		var got, viaNew []Entry[int]
		a := NewWithEmitter(func(_ context.Context, e Entry[int]) error {
			got = append(got, e)
			return nil
		}, opts...)
		b := New(func(_ context.Context, key, line string, when time.Time, data int) error {
			viaNew = append(viaNew, Entry[int]{Key: key, Line: line, When: when, Data: data})
			return nil
		}, opts...)
		ctx := context.Background()
		for _, stage := range []*Aggregator[int]{a, b} {
			for i, raw := range lines {
				if err := stage.Add(ctx, "c1", raw, i); err != nil {
					t.Fatal(err)
				}
			}
			if err := stage.Stop(ctx); err != nil {
				t.Fatal(err)
			}
			if stage.Len() != 0 || stage.Bytes() != 0 {
				t.Fatalf("fragments still buffered after Stop: Len=%d Bytes=%d", stage.Len(), stage.Bytes())
			}
		}

		perKey := map[string][]Entry[int]{}
		unflagged := make([]Entry[int], 0, len(got))
		for _, e := range got {
			perKey[e.Key] = append(perKey[e.Key], e)
			e.Truncated = false
			unflagged = append(unflagged, e)
		}
		if !slices.Equal(unflagged, viaNew) {
			t.Fatalf("New and NewWithEmitter differ:\n    New: %+v\nemitter: %+v", viaNew, unflagged)
		}
		if len(perKey) != len(fed) {
			t.Fatalf("got entries for %d keys, input has %d", len(perKey), len(fed))
		}

		for key, in := range fed {
			entries := perKey[key]
			for n, e := range entries {
				// Data is the index of the entry's first source line, so an
				// entry stands for everything from there up to the next one.
				if len(in) == 0 || in[0].index != e.Data {
					t.Fatalf("%s entry %d starts at line %d, remaining input is %+v", key, n, e.Data, in)
				}
				want, last := "", ""
				for len(in) > 0 && (n == len(entries)-1 || in[0].index < entries[n+1].Data) {
					last = in[0].content
					want += last
					in = in[1:]
				}

				switch {
				case !e.Truncated:
					if e.Line != want {
						t.Fatalf("%s entry %d is %q, want %q, and is not flagged (maxLines=%d maxBytes=%d)",
							key, n, e.Line, want, maxLines, maxBytes)
					}
				case !capped:
					t.Fatalf("%s entry %d %q is flagged without caps", key, n, e.Line)
				case !strings.HasPrefix(want, e.Line):
					t.Fatalf("%s entry %d is %q, not a prefix of %q", key, n, e.Line, want)
				case e.Line == want && last != "":
					// A cap always takes from the end, so nothing can be
					// missing unless the last source line had no content and
					// only its CRI prefix was lost.
					t.Fatalf("%s entry %d %q is flagged but complete (maxLines=%d maxBytes=%d)",
						key, n, e.Line, maxLines, maxBytes)
				}
			}
			if len(in) != 0 {
				t.Fatalf("%s lost lines %+v", key, in)
			}
		}
	})
}
