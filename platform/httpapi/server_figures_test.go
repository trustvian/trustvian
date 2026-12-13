package httpapi_test

// Task 110, D1–D3: the figures the Overview used to derive from one loaded
// page are the server's, over the whole scope or run.
//
// Each test reads more than one page and asserts the summary is the same on
// every page: a figure about the record cannot change with the page size.

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"

	"trustvian-platform"
)

type recentRunCountsBody struct {
	StatusCounts map[string]string `json:"status_counts"`
	RunCount     string            `json:"run_count"`
	NextAfter    string            `json:"next_after"`
	Runs         []struct {
		ID string `json:"id"`
	} `json:"evaluation_runs"`
}

func readRecentRunCounts(t *testing.T, a *api, path string) recentRunCountsBody {
	t.Helper()
	response := a.do("GET", path, nil)
	a.mustStatus(response, 200, path)
	var body recentRunCountsBody
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return body
}

// TestRecentRunsCarryTheScopesStatusCounts is task 110's server test 1.
func TestRecentRunsCarryTheScopesStatusCounts(t *testing.T) {
	a := newAPI(t)
	a.seedRecentRuns() // run-1 (cand-1), run-2 (cand-2), run-3 (cand-1): pending

	// 70 runs in all: 3 seeded pending, then 40 running and 27 completed.
	for i := range 67 {
		id := fmt.Sprintf("bulk-%02d", i)
		candidate := "cand-1"
		if i%2 == 1 {
			candidate = "cand-2"
		}
		a.mustStatus(a.do("POST", "/v1/evaluation-runs", map[string]string{
			"id": id, "candidate_id": candidate,
			"environment": testEnvironment, "behavioral_profile": testProfile,
		}), 201, "create "+id)
		a.mustStatus(a.do("POST", "/v1/evaluation-runs/"+id+"/start", nil), 200, "start "+id)
		if i >= 40 {
			a.mustStatus(a.do("POST", "/v1/evaluation-runs/"+id+"/complete", nil), 200, "complete "+id)
		}
	}
	want := map[string]string{"pending": "3", "running": "40", "completed": "27"}

	first := readRecentRunCounts(t, a, "/v1/projects/proj-1/evaluation-runs/recent")
	if first.NextAfter == "" || len(first.Runs) != 64 {
		t.Fatalf("first page = %d rows, next_after %q; want 64 and a cursor", len(first.Runs), first.NextAfter)
	}
	second := readRecentRunCounts(t, a,
		"/v1/projects/proj-1/evaluation-runs/recent?after="+first.NextAfter)
	small := readRecentRunCounts(t, a, "/v1/projects/proj-1/evaluation-runs/recent?limit=1")
	for name, page := range map[string]recentRunCountsBody{"first": first, "second": second, "limit=1": small} {
		if fmt.Sprint(page.StatusCounts) != fmt.Sprint(want) || page.RunCount != "70" {
			t.Errorf("%s page counts = %v, run_count %q; want %v and \"70\"",
				name, page.StatusCounts, page.RunCount, want)
		}
		var sum uint64
		for _, v := range page.StatusCounts {
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				t.Fatalf("%s page: count %q is not a decimal string", name, v)
			}
			sum += n
		}
		if strconv.FormatUint(sum, 10) != page.RunCount {
			t.Errorf("%s page: counts sum to %d, run_count %q", name, sum, page.RunCount)
		}
		if _, ok := page.StatusCounts["failed"]; ok {
			t.Errorf("%s page: a status with no runs is published", name)
		}
	}

	// The narrowings count only their scope.
	candidate := readRecentRunCounts(t, a, "/v1/projects/proj-1/evaluation-runs/recent?candidate_id=cand-2")
	if candidate.RunCount != "34" || candidate.StatusCounts["pending"] != "1" {
		t.Errorf("candidate counts = %v, run_count %q; want 34 with 1 pending",
			candidate.StatusCounts, candidate.RunCount)
	}
	agent := readRecentRunCounts(t, a, "/v1/projects/proj-1/evaluation-runs/recent?agent_id=agent-1")
	if agent.RunCount != "70" {
		t.Errorf("agent run_count = %q, want \"70\"", agent.RunCount)
	}

	// An empty scope publishes an empty object and zero, never null.
	response := a.do("GET", "/v1/projects/proj-2/evaluation-runs/recent", nil)
	if !strings.Contains(response.Body.String(), `"status_counts":{}`) ||
		!strings.Contains(response.Body.String(), `"run_count":"0"`) {
		t.Errorf("empty scope = %s", response.Body.String())
	}
}

type promotionCountsBody struct {
	OutcomeCounts  map[string]string `json:"outcome_counts"`
	PromotionCount string            `json:"promotion_count"`
	NextAfter      string            `json:"next_after"`
	Promotions     []struct {
		ID string `json:"id"`
	} `json:"promotions"`
}

func readPromotionCounts(t *testing.T, a *api, path string) promotionCountsBody {
	t.Helper()
	response := a.do("GET", path, nil)
	a.mustStatus(response, 200, path)
	var body promotionCountsBody
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return body
}

// TestPromotionsCarryTheProjectsOutcomeCounts is task 110's server test 2.
func TestPromotionsCarryTheProjectsOutcomeCounts(t *testing.T) {
	a := newAPI(t)
	a.completeRun("run-ref", "cand-1", []string{"read"})
	a.completeRun("run-can", "cand-2", []string{"read", "export"})
	a.seedPromotionTarget()
	maxUint := platform.FormatSequence(math.MaxUint64)

	// 66 decisions: the candidate adds one behavior, so a zero limit rejects
	// and an unbounded one accepts.
	for i := range 66 {
		added := maxUint
		if i%3 == 0 {
			added = "0"
		}
		a.mustStatus(a.do("POST", "/v1/promotions",
			promotionRequestBody(fmt.Sprintf("promo-%03d", i), added, maxUint, maxUint)),
			201, "seed promotion")
	}
	want := map[string]string{"accepted": "44", "rejected": "22"}

	first := readPromotionCounts(t, a, "/v1/projects/proj-1/promotions")
	if first.NextAfter == "" {
		t.Fatalf("first page has no cursor; the fixture must span two pages")
	}
	second := readPromotionCounts(t, a, "/v1/projects/proj-1/promotions?after="+first.NextAfter)
	for name, page := range map[string]promotionCountsBody{"first": first, "second": second} {
		if fmt.Sprint(page.OutcomeCounts) != fmt.Sprint(want) || page.PromotionCount != "66" {
			t.Errorf("%s page counts = %v, promotion_count %q; want %v and \"66\"",
				name, page.OutcomeCounts, page.PromotionCount, want)
		}
	}

	a.mustStatus(a.do("POST", "/v1/projects", map[string]string{
		"id": "proj-empty", "name": "Empty"}), 201, "create project")
	response := a.do("GET", "/v1/projects/proj-empty/promotions", nil)
	if !strings.Contains(response.Body.String(), `"outcome_counts":{}`) ||
		!strings.Contains(response.Body.String(), `"promotion_count":"0"`) {
		t.Errorf("empty project = %s", response.Body.String())
	}
}

// seedPromotionTarget ranks the run environment and creates a forward target,
// as seedPromotable does, for runs the caller has already completed.
func (a *api) seedPromotionTarget() {
	a.t.Helper()
	source := decodeEnvironment(a.t, a.do(
		"GET", "/v1/projects/proj-1/environments/"+testEnvironment, nil).Body.Bytes())
	a.mustStatus(a.do("POST",
		"/v1/projects/proj-1/environments/"+testEnvironment+"/configure", map[string]any{
			"revision": source.Revision, "rank": uint16(30),
		}), 200, "rank the source")
	a.mustStatus(a.do("POST", "/v1/environments", map[string]any{
		"project_id": "proj-1", "ref": "production", "name": "Production", "rank": 40,
	}), 201, "create the target")
}

type rankedBehaviorsBody struct {
	Order     string `json:"order"`
	Behaviors []struct {
		FingerprintID string `json:"fingerprint_id"`
		Observations  string `json:"observations"`
	} `json:"behaviors"`
	NextAfter string `json:"next_after"`
}

// TestRunBehaviorsRankByObservations is task 110's server test 3.
func TestRunBehaviorsRankByObservations(t *testing.T) {
	a := newAPI(t)
	a.seedRunning("run-1")
	// fp-c ×3, fp-a ×2, fp-b ×2, fp-d ×1: the tie between a and b is broken by
	// fingerprint ascending.
	var sequence uint64
	for _, op := range []string{"c", "a", "b", "c", "d", "a", "b", "c"} {
		sequence++
		a.mustStatus(a.do("POST", "/v1/evaluation-runs/run-1/records",
			envelope(sequence, apiRecord(fmt.Sprintf("evt-%d", sequence), "fp-"+op, op))),
			200, "ingest")
	}
	a.mustStatus(a.do("POST", "/v1/evaluation-runs/run-1/complete", nil), 200, "complete")

	var seen []string
	path := "/v1/evaluation-runs/run-1/behaviors?order=observations_desc&limit=1"
	for range 6 {
		response := a.do("GET", path, nil)
		a.mustStatus(response, 200, path)
		var page rankedBehaviorsBody
		if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if page.Order != "observations_desc" {
			t.Errorf("order = %q, want observations_desc", page.Order)
		}
		for _, b := range page.Behaviors {
			seen = append(seen, b.FingerprintID+"="+b.Observations)
		}
		if page.NextAfter == "" {
			break
		}
		path = "/v1/evaluation-runs/run-1/behaviors?order=observations_desc&limit=1&after=" + page.NextAfter
	}
	if got := strings.Join(seen, ","); got != "fp-c=3,fp-a=2,fp-b=2,fp-d=1" {
		t.Errorf("ranked pages = %s, want each behavior once, by count, ties by fingerprint", got)
	}

	// Without the parameter the route is fingerprint order, and says so.
	response := a.do("GET", "/v1/evaluation-runs/run-1/behaviors", nil)
	var plain rankedBehaviorsBody
	if err := json.Unmarshal(response.Body.Bytes(), &plain); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var ids []string
	for _, b := range plain.Behaviors {
		ids = append(ids, b.FingerprintID)
	}
	if plain.Order != "fingerprint_id_asc" || strings.Join(ids, ",") != "fp-a,fp-b,fp-c,fp-d" {
		t.Errorf("default = %q %v, want fingerprint_id_asc in fingerprint order", plain.Order, ids)
	}

	for _, query := range []string{
		"?order=observations", "?order=OBSERVATIONS_DESC",
		"?order=observations_desc&after=fp-a",
		"?order=observations_desc&after=0000000000000000000x.fp-a",
		"?order=observations_desc&after=99999999999999999999.fp-a",
	} {
		a.mustStatus(a.do("GET", "/v1/evaluation-runs/run-1/behaviors"+query, nil), 400, query)
	}
}
