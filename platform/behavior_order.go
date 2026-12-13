package platform

// The order a run's behavior set is read in (task 110, D3).
//
// The default is fingerprint byte order, the order task 078 published. The
// second answers "which behaviors did this run do most" on the server, so a
// reader no longer ranks one alphabetical page and calls it the top: rows are
// ordered by their authoritative observation count, highest first, ties broken
// by fingerprint ascending.
//
// No index and no schema step: a run holds at most maxBehaviorEntries entries
// and they are already read whole, so the order is a bounded sort at read
// time. A live run's counts move between reads, so paging through this order
// while a run ingests can repeat or skip a behavior whose count changed; the
// first page is exact at the moment it was read.

import (
	"fmt"
	"sort"
	"strconv"
)

// BehaviorOrder names the order of a run's behavior page.
type BehaviorOrder string

const (
	// BehaviorOrderFingerprint is fingerprint byte order, ascending: the
	// route's order before task 110 and still its default.
	BehaviorOrderFingerprint BehaviorOrder = "fingerprint_id_asc"

	// BehaviorOrderObservations is observation count descending, ties by
	// fingerprint ascending.
	BehaviorOrderObservations BehaviorOrder = "observations_desc"
)

// ParseBehaviorOrder reads the wire value of an order. Empty is the default;
// anything else this code does not know is ErrInvalidID, never a guess.
func ParseBehaviorOrder(s string) (BehaviorOrder, error) {
	switch BehaviorOrder(s) {
	case "", BehaviorOrderFingerprint:
		return BehaviorOrderFingerprint, nil
	case BehaviorOrderObservations:
		return BehaviorOrderObservations, nil
	default:
		return "", fmt.Errorf("%w: %q is not a behavior order", ErrInvalidID, preview(s))
	}
}

// behaviorCountDigits is the fixed width of a count in a ranked cursor:
// enough for every uint64.
const behaviorCountDigits = 20

// FormatBehaviorCursor renders the cursor that resumes after entry in order.
//
// Fingerprint order's cursor is the fingerprint, as it always was. The ranked
// order's is the composite (count, fingerprint) ADR 0063 set for recency: the
// fixed-width zero-padded count, a dot, then the fingerprint. The width makes
// it unambiguous whatever the fingerprint contains.
func FormatBehaviorCursor(order BehaviorOrder, entry BehaviorEntry) string {
	if order == BehaviorOrderObservations {
		return fmt.Sprintf("%0*d.%s", behaviorCountDigits, entry.Observations, entry.FingerprintID)
	}
	return entry.FingerprintID
}

// behaviorRankCursor is a position in the ranked order.
type behaviorRankCursor struct {
	observations  uint64
	fingerprintID string
}

// parseBehaviorRankCursor reads a ranked cursor, refusing anything
// FormatBehaviorCursor would not have written.
func parseBehaviorRankCursor(s string) (behaviorRankCursor, error) {
	if len(s) < behaviorCountDigits+2 || s[behaviorCountDigits] != '.' {
		return behaviorRankCursor{}, fmt.Errorf("%w: %q is not a ranked behavior cursor", ErrInvalidID, preview(s))
	}
	digits := s[:behaviorCountDigits]
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return behaviorRankCursor{}, fmt.Errorf("%w: %q is not a ranked behavior cursor", ErrInvalidID, preview(s))
		}
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return behaviorRankCursor{}, fmt.Errorf("%w: %q is not a ranked behavior cursor", ErrInvalidID, preview(s))
	}
	id := s[behaviorCountDigits+1:]
	if err := validateID("ranked behavior cursor fingerprint", id); err != nil {
		return behaviorRankCursor{}, err
	}
	return behaviorRankCursor{observations: n, fingerprintID: id}, nil
}

// rankedBehaviorPage returns the page after `after` in observation order.
// entries is not modified.
func rankedBehaviorPage(entries []BehaviorEntry, after string, limit int) ([]BehaviorEntry, error) {
	ranked := make([]BehaviorEntry, len(entries))
	copy(ranked, entries)
	sort.Slice(ranked, func(i, j int) bool {
		return behaviorRanksBefore(ranked[i], ranked[j])
	})

	start := 0
	if after != "" {
		cursor, err := parseBehaviorRankCursor(after)
		if err != nil {
			return nil, err
		}
		pivot := BehaviorEntry{Observations: cursor.observations, FingerprintID: cursor.fingerprintID}
		// Exclusive and by value, not by position: the first entry that ranks
		// strictly after the cursor's.
		start = sort.Search(len(ranked), func(i int) bool {
			return behaviorRanksBefore(pivot, ranked[i])
		})
	}
	end := min(start+limit, len(ranked))
	return ranked[start:end], nil
}

// behaviorRanksBefore is the ranked order: more observations first, then
// fingerprint ascending. Fingerprints are unique in a run, so it is total.
func behaviorRanksBefore(a, b BehaviorEntry) bool {
	if a.Observations != b.Observations {
		return a.Observations > b.Observations
	}
	return a.FingerprintID < b.FingerprintID
}
