package platform

// Task 110, D1 and D2, on every backend: a page and its scope's counts come
// from one snapshot, the counts cover the scope rather than the page, and a
// status or outcome with nothing in it is absent.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestServerFigureConformance(t *testing.T) {
	backends := conformanceBackends(t)
	if len(backends) < 2 {
		t.Fatal("no backends to test; the suite would pass vacuously")
	}
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			t.Run("run-status-counts", func(t *testing.T) { conformRunStatusCounts(t, backend.open) })
			t.Run("promotion-outcome-counts", func(t *testing.T) { conformPromotionOutcomeCounts(t, backend.open) })
		})
	}
}

func conformRunStatusCounts(t *testing.T, open func(testing.TB) Store) {
	ctx := context.Background()
	store := open(t)
	t0 := recencyFixture(t, store)

	// r-a completed, r-c running; everything else stays pending.
	for _, step := range []struct {
		id       EvaluationRunID
		complete bool
	}{{"r-a", true}, {"r-c", false}} {
		current, err := store.EvaluationRun(ctx, step.id)
		if err != nil {
			t.Fatal(err)
		}
		next, err := current.Start(t0.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateEvaluationRun(ctx, current, next); err != nil {
			t.Fatal(err)
		}
		if step.complete {
			done, err := next.Complete(t0.Add(2 * time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			if err := store.UpdateEvaluationRun(ctx, next, done); err != nil {
				t.Fatal(err)
			}
		}
	}

	pages, ok := store.(RecentRunPageStore)
	if !ok {
		t.Fatal("the store does not count runs by status")
	}
	cases := []struct {
		name  string
		scope RunScope
		want  string
		total uint64
	}{
		{"project", RunScope{ProjectID: "proj-1"}, "map[completed:1 pending:4 running:1]", 6},
		{"agent", RunScope{AgentID: "agent-1"}, "map[completed:1 pending:3 running:1]", 5},
		{"candidate", RunScope{CandidateID: "cand-2"}, "map[pending:1]", 1},
		{"other project", RunScope{ProjectID: "proj-2"}, "map[pending:1]", 1},
	}
	for _, tc := range cases {
		var after RecencyCursor
		for page := 0; ; page++ {
			if page > 10 {
				t.Fatalf("%s: paging did not end", tc.name)
			}
			got, err := pages.RecentEvaluationRunPage(ctx, tc.scope, after, 2)
			if err != nil {
				t.Fatalf("%s: RecentEvaluationRunPage() error = %v", tc.name, err)
			}
			if fmt.Sprint(got.StatusCounts) != tc.want || got.StatusCounts.Total() != tc.total {
				t.Errorf("%s page %d counts = %v (total %d), want %s (total %d)",
					tc.name, page, got.StatusCounts, got.StatusCounts.Total(), tc.want, tc.total)
			}
			if len(got.Runs) < 2 {
				break
			}
			last := got.Runs[len(got.Runs)-1]
			after = RecencyCursor{Key: last.Key, ID: string(last.Run.ID())}
		}
	}

	if _, err := pages.RecentEvaluationRunPage(ctx, RunScope{}, RecencyCursor{}, 1); !errors.Is(err, ErrRunScope) {
		t.Errorf("an empty scope error = %v, want ErrRunScope", err)
	}
}

func conformPromotionOutcomeCounts(t *testing.T, open func(testing.TB) Store) {
	ctx := context.Background()
	store := open(t)
	seedPromotionFixture(t, store, "proj-1")
	seedPromotionFixture(t, store, "proj-2")

	pages, ok := store.(ProjectPromotionPageStore)
	if !ok {
		t.Fatal("the store does not count promotions by outcome")
	}
	empty, err := pages.ProjectPromotionPage(ctx, "proj-2", "", MaxPromotionPage)
	if err != nil {
		t.Fatalf("ProjectPromotionPage(empty) error = %v", err)
	}
	if len(empty.OutcomeCounts) != 0 || len(empty.Promotions) != 0 {
		t.Errorf("an empty project = %+v, want no counts and no rows", empty)
	}

	const total = 5
	for i := range total {
		if err := store.CreatePromotion(ctx, promotionFor(t, store, "proj-1", fmt.Sprintf("promo-%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	var after PromotionID
	for page := 0; ; page++ {
		if page > 10 {
			t.Fatal("paging did not end")
		}
		got, err := pages.ProjectPromotionPage(ctx, "proj-1", after, 2)
		if err != nil {
			t.Fatalf("ProjectPromotionPage() error = %v", err)
		}
		if got.OutcomeCounts.Total() != total || len(got.OutcomeCounts) != 1 {
			t.Errorf("page %d counts = %v, want every one of the %d promotions under one outcome",
				page, got.OutcomeCounts, total)
		}
		for outcome := range got.OutcomeCounts {
			if !outcome.valid() {
				t.Errorf("page %d counts an unknown outcome %q", page, outcome)
			}
		}
		if len(got.Promotions) < 2 {
			break
		}
		after = got.Promotions[len(got.Promotions)-1].ID()
	}

	if _, err := pages.ProjectPromotionPage(ctx, "absent", "", 1); !errors.Is(err, ErrStoreNotFound) {
		t.Errorf("a missing project error = %v, want ErrStoreNotFound", err)
	}
	if _, err := pages.ProjectPromotionPage(ctx, "proj-1", "", MaxPromotionPage+1); !errors.Is(err, ErrInvalidID) {
		t.Errorf("an oversized page error = %v, want ErrInvalidID", err)
	}
}

// BenchmarkRecentRunPageOn10kRuns measures D1's cost on a 10,000-run project,
// against the page alone, on SQLite (task 110, Phase B). The counts are a scan
// of the scope's runs; this is the figure "What shipped" records.
func BenchmarkRecentRunPageOn10kRuns(b *testing.B) {
	ctx := context.Background()
	store, err := OpenSQLiteStore(ctx, ":memory:")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = store.Close() })
	seedParents(b, store)
	seedCandidate(b, store)
	t0 := time.Date(2026, 10, 4, 9, 0, 0, 0, time.UTC)
	for i := range 10_000 {
		run := mustRun(b, EvaluationRunID(fmt.Sprintf("run-%05d", i)), "cand-1", t0.Add(time.Duration(i)*time.Second))
		if err := store.CreateEvaluationRun(ctx, run); err != nil {
			b.Fatal(err)
		}
	}
	scope := RunScope{ProjectID: "proj-1"}

	b.Run("page-only", func(b *testing.B) {
		for b.Loop() {
			if _, err := store.RecentEvaluationRuns(ctx, scope, RecencyCursor{}, MaxListPage); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("page-and-counts", func(b *testing.B) {
		for b.Loop() {
			page, err := store.RecentEvaluationRunPage(ctx, scope, RecencyCursor{}, MaxListPage)
			if err != nil {
				b.Fatal(err)
			}
			if page.StatusCounts.Total() != 10_000 {
				b.Fatalf("counted %d runs", page.StatusCounts.Total())
			}
		}
	})
}
