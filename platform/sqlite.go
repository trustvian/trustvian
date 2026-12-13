package platform

// Local SQLite persistence for platform control and evaluation state.
//
// Lives in package platform, not a subpackage, because EvaluationAggregate
// and BehaviorSnapshot hold unexported fields and a private bound marker.
// Restoring them from a subpackage would need an exported constructor taking
// stored fields — which would hand every caller a way to forge trusted
// evidence and defeat the marker tasks 053-056 rely on. The cost is that the
// driver becomes a dependency of this package; the alternative was worse.
//
// See docs/adr/0030-local-persistence-stores-authoritative-bounded-state.md.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	trustvian "github.com/trustvian/trustvian"
	"github.com/trustvian/trustvian/event"

	_ "modernc.org/sqlite" // pure-Go driver: no CGO requirement
)

// SchemaVersion is the platform persistence schema version.
//
// Deliberately independent of the Trustvian release version, the core
// file-store version, the core PostgreSQL baseline version, and the config
// schema version. They change for different reasons, and coupling them would
// force a migration on an unrelated release or hide a real one behind an
// unchanged number.
const SchemaVersion = 15

// Table names. Compile-time constants: these are the only identifiers that
// ever appear in assembled SQL. Every caller-supplied value is a bound
// parameter.
const (
	tableSchemaVersion = "platform_schema_version"
	tableProjects      = "platform_projects"
	tableAgents        = "platform_agents"
	tableCandidates    = "platform_candidates"
	tableRuns          = "platform_evaluation_runs"
	tableAggregates    = "platform_evaluation_aggregates"
	tableSnapshots     = "platform_behavior_snapshots"
	tableEntries       = "platform_behavior_entries"

	// Added by schema v2: one ingest cursor row per run.
	tableIngestState = "platform_evaluation_ingest_state"

	// Added by schema v3: the environment registry a run's EnvironmentRef
	// resolves against, keyed by (project_id, ref).
	tableEnvironments = "platform_environments"

	// Added by schema v4: one immutable row per recorded promotion decision.
	tablePromotions = "platform_promotions"

	// Added by schema v7, task 067: one row per retained observation, and one
	// row per run describing what that run's retained history *is*.
	//
	// Two tables rather than a count column on the run, for the reason the
	// aggregate and the behavior snapshot are two tables: the history row
	// exists exactly when retention has happened, and its absence beside a
	// non-zero record count is what distinguishes a run that predates
	// retention from one that retained everything.
	tableObservations       = "platform_observations"
	tableObservationHistory = "platform_observation_history"
)

// indexPromotionsByProject supports the one query that is not a primary-key
// lookup: the project-scoped promotion page. Named as a constant for the same
// reason table names are — it is the only identifier assembled into SQL.
const indexPromotionsByProject = "platform_promotions_by_project"

// The v5 indexes, one per child collection task 074 added.
//
// Each backs a `WHERE parent = ? AND id > ? ORDER BY id LIMIT ?` scan. Without
// them those three are full table scans filtered in the engine, which is fine
// on a laptop and is not fine anywhere else. `platform_projects` needs none:
// its collection ranges along the primary key.
//
// The column order is (parent, id) rather than (id, parent) because the parent
// is an equality predicate and the id is the range — an index that led with id
// would have to scan every child of every parent.
const (
	indexAgentsByProject   = "platform_agents_by_project"
	indexCandidatesByAgent = "platform_candidates_by_agent"
	indexRunsByCandidate   = "platform_runs_by_candidate"
)

// The v7 indexes, one per access pattern task 082 stated for 085 and 076, and
// none that is not.
//
// Every one is **run-scoped first**, because every access pattern in those two
// is scoped to a run: a trace id and a session id are producer-supplied and a
// global index on either would invite the cross-run key task 084 forbids. Each
// ends in `sequence` so the page order is the index order and a resolution scan
// never sorts.
//
// **The middle column is a digest, not the value.** PostgreSQL refuses a B-tree
// entry over roughly 2704 bytes at INSERT time, and none of the three indexed
// values has a length bound the ingest path enforces — see
// observationCorrelationColumns. Indexing the raw value would let an already
// accepted record fail on insert and roll back its whole ingest, on PostgreSQL
// and not on SQLite. The digest is bounded, so the key is bounded, and the value
// is stored whole beside it. A lookup filters on both.
//
// The (run_id, sequence) pattern needs no index of its own — it is the primary
// key. `parent_span_id` gets none deliberately: task 084 states that nothing
// indexes it and that this task must not either, because it is meaningful only
// beside a trace id and an index would suggest otherwise.
const (
	indexObservationsByFingerprint = "platform_observations_by_fingerprint"
	indexObservationsByTrace       = "platform_observations_by_trace"
	indexObservationsBySession     = "platform_observations_by_session"
)

// schemaTables is every table this schema owns, and the allowlist a test
// asserts against so an event, scorecard, or gate-result table cannot appear
// without something failing.
var schemaTables = schemaTablesV15

// SQLiteStore is the local persistence adapter.
//
// Implements ControlStore and EvaluationStore. Safe for concurrent use.
type SQLiteStore struct {
	db *sql.DB
}

var (
	_ ControlStore    = (*SQLiteStore)(nil)
	_ EvaluationStore = (*SQLiteStore)(nil)
)

// OpenSQLiteStore opens or initializes a platform database at path.
//
// A fresh database gets schema version 1, created and stamped in one
// transaction. An existing version 1 is verified and used. Anything else —
// an unknown version, or recognized tables with no version metadata — fails
// closed with ErrStoreSchemaVersion rather than being adopted.
//
// Pass ":memory:" for an ephemeral database. Each such call owns a private
// one: two stores opened this way share no projects, runs, or evidence, and
// closing one does not disturb the other. It does not survive Close — a
// later ":memory:" open is a new empty database, and a file path is what
// provides persistence across a restart.
func OpenSQLiteStore(ctx context.Context, path string) (*SQLiteStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("%w: empty database path", ErrStoreCorrupt)
	}

	// foreign_keys is per-connection, so a pragma run once against a pool is
	// a guarantee that lapses the moment the pool opens a second connection.
	// Setting it in the DSN applies it to every connection the pool creates.
	// busy_timeout bounds lock waiting instead of blocking forever.
	//
	// ":memory:" is passed through unchanged, which is what keeps two stores
	// independent. A shared-cache DSN — file::memory:?cache=shared — names one
	// process-wide database, so every store opened with it would see the same
	// projects, runs and evidence. For platform state that is not a
	// convenience, it is a cross-store identity leak.
	dsn := path + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("platform: open sqlite: %w", err)
	}

	// One writer. SQLite serializes writes anyway, and a single connection
	// makes the foreign-key pragma above true for every statement this store
	// issues rather than true for whichever connection happened to run it.
	//
	// It also carries the in-memory database. A private ":memory:" database
	// lives in its connection, so the pool must hold that one connection open
	// for the store's lifetime — hence an explicit idle connection and no
	// lifetime expiry. A file-backed store does not depend on this; it is
	// stated so a later pool change cannot silently discard memory state.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)

	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("platform: open sqlite: %w", err)
	}

	store := &SQLiteStore{db: db}
	if err := store.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return store, nil
}

// Close releases the database handle.
func (s *SQLiteStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// ---------------------------------------------------------------------
// Schema
// ---------------------------------------------------------------------

// migrate brings an empty database to SchemaVersion, verifies one already at
// it, and refuses everything else.
func (s *SQLiteStore) migrate(ctx context.Context) error {
	present, err := s.tablesPresent(ctx)
	if err != nil {
		return err
	}

	hasVersionTable := slices.Contains(present, tableSchemaVersion)
	hasDataTable := slices.ContainsFunc(present, func(name string) bool {
		return name != tableSchemaVersion
	})

	switch {
	case hasVersionTable:
		return s.verifySchema(ctx)

	case hasDataTable:
		// Recognized tables with no version metadata. Stamping this as fresh
		// would silently adopt data this code has never seen, so it is
		// refused: the safe reading is "something else wrote here".
		return fmt.Errorf(
			"%w: platform tables %v exist without version metadata",
			ErrStoreSchemaVersion, present)

	default:
		return s.createSchema(ctx)
	}
}

// verifySchema accepts a database only when the version says 1 *and* the
// whole schema is actually there.
//
// A version row is a claim, not proof. A partial restore, an interrupted
// copy, or a manual DROP can leave metadata saying v1 beside a schema missing
// half its tables — and accepting that would mean the first write fails
// somewhere deep instead of at open, with the damage already invisible.
//
// Nothing is recreated. There is no v1 repair migration in this task: a
// partial v1 schema is operator-visible damage, and silently rebuilding a
// table would discard whatever else went missing with it.
func (s *SQLiteStore) verifySchema(ctx context.Context) error {
	version, err := s.storedSchemaVersion(ctx)
	if err != nil {
		return err
	}

	switch version {
	case SchemaVersion:
		return s.requireTables(ctx, SchemaVersion, schemaTables)

	case schemaVersionV14:
		// Task 107-A's schema, before the runner's own facts. v15 adds
		// columns only, so the table set is the current one.
		if err := s.requireTables(ctx, schemaVersionV14, schemaTablesV14); err != nil {
			return err
		}
		return s.migrateV14ToV15(ctx)

	case schemaVersionV13:
		// Task 081's schema, before task 107's gate snapshot. v14 adds a
		// column only, so the table set is the current one.
		if err := s.requireTables(ctx, schemaVersionV13, schemaTablesV13); err != nil {
			return err
		}
		return s.migrateV13ToCurrent(ctx)

	case schemaVersionV12:
		// Task 086's schema, before task 081's fidelity counts. v13 adds a
		// column only, so the table set is the current one.
		if err := s.requireTables(ctx, schemaVersionV12, schemaTablesV12); err != nil {
			return err
		}
		return s.migrateV12ToCurrent(ctx)

	case schemaVersionV11:
		// Task 087's schema, before task 086's scenario provenance columns.
		// v12 adds columns only, so the table set is the current one.
		if err := s.requireTables(ctx, schemaVersionV11, schemaTablesV11); err != nil {
			return err
		}
		return s.migrateV11ToCurrent(ctx)

	case schemaVersionV10:
		// Task 101's schema, before task 087's per-behavior operational
		// columns. v11 adds columns only, so the table set is the current one.
		if err := s.requireTables(ctx, schemaVersionV10, schemaTablesV10); err != nil {
			return err
		}
		return s.migrateV10ToCurrent(ctx)

	case schemaVersionV9:
		// Task 078's schema, before task 101's recency keys. v10 adds
		// columns and indexes only, so the table set is the current one.
		if err := s.requireTables(ctx, schemaVersionV9, schemaTablesV9); err != nil {
			return err
		}
		if err := s.migrateV9ToV10(ctx); err != nil {
			return err
		}
		return s.migrateV10ToCurrent(ctx)

	case schemaVersionV8:
		// Issue 131's schema, before task 078's scenario executions: the
		// last version without them.
		if err := s.requireTables(ctx, schemaVersionV8, schemaTablesV8); err != nil {
			return err
		}
		return s.migrateV8ToCurrent(ctx)

	case schemaVersionV7:
		// Task 067's tables, before issue 131's promotion columns. v8 adds
		// columns only, so the table set is the current one.
		if err := s.requireTables(ctx, schemaVersionV7, schemaTablesV7); err != nil {
			return err
		}
		if err := s.migrateV7ToV8(ctx); err != nil {
			return err
		}
		return s.migrateV8ToCurrent(ctx)

	case schemaVersionV1:
		// A task 057 database. Its own schema must be complete before it is
		// migrated: a partial v1 is damage, and migrating on top of damage
		// would bury it under a version number claiming everything is fine.
		if err := s.requireTables(ctx, schemaVersionV1, schemaTablesV1); err != nil {
			return err
		}
		if err := s.migrateV1ToV2(ctx); err != nil {
			return err
		}
		// Then forward, one step at a time: a v1 database reaches v5 through
		// v2, v3 and v4 rather than through separately-maintained jumps.
		if err := s.migrateV2ToV3(ctx); err != nil {
			return err
		}
		if err := s.migrateV3ToV4(ctx); err != nil {
			return err
		}
		if err := s.migrateV4ToV5(ctx); err != nil {
			return err
		}
		if err := s.migrateV5ToV6(ctx); err != nil {
			return err
		}
		if err := s.migrateV6ToV7(ctx); err != nil {
			return err
		}
		if err := s.migrateV7ToV8(ctx); err != nil {
			return err
		}
		return s.migrateV8ToCurrent(ctx)

	case schemaVersionV2:
		if err := s.requireTables(ctx, schemaVersionV2, schemaTablesV2); err != nil {
			return err
		}
		if err := s.migrateV2ToV3(ctx); err != nil {
			return err
		}
		if err := s.migrateV3ToV4(ctx); err != nil {
			return err
		}
		if err := s.migrateV4ToV5(ctx); err != nil {
			return err
		}
		if err := s.migrateV5ToV6(ctx); err != nil {
			return err
		}
		if err := s.migrateV6ToV7(ctx); err != nil {
			return err
		}
		if err := s.migrateV7ToV8(ctx); err != nil {
			return err
		}
		return s.migrateV8ToCurrent(ctx)

	case schemaVersionV3:
		if err := s.requireTables(ctx, schemaVersionV3, schemaTablesV3); err != nil {
			return err
		}
		if err := s.migrateV3ToV4(ctx); err != nil {
			return err
		}
		if err := s.migrateV4ToV5(ctx); err != nil {
			return err
		}
		if err := s.migrateV5ToV6(ctx); err != nil {
			return err
		}
		if err := s.migrateV6ToV7(ctx); err != nil {
			return err
		}
		if err := s.migrateV7ToV8(ctx); err != nil {
			return err
		}
		return s.migrateV8ToCurrent(ctx)

	case schemaVersionV6:
		// A task 084 database: v4's tables, v5's indexes and v6's columns, and
		// no observation history. Told apart from v4 and v5 by the stamped
		// version alone, which is why it needs a case rather than a table check.
		if err := s.requireTables(ctx, schemaVersionV6, schemaTablesV6); err != nil {
			return err
		}
		if err := s.migrateV6ToV7(ctx); err != nil {
			return err
		}
		if err := s.migrateV7ToV8(ctx); err != nil {
			return err
		}
		return s.migrateV8ToCurrent(ctx)

	case schemaVersionV5:
		// v5 and v6 hold the same tables — schema 6 adds columns, not tables —
		// so the table check cannot tell them apart and the stamped version is
		// the only distinction, exactly as with v4.
		if err := s.requireTables(ctx, schemaVersionV5, schemaTablesV4); err != nil {
			return err
		}
		if err := s.migrateV5ToV6(ctx); err != nil {
			return err
		}
		if err := s.migrateV6ToV7(ctx); err != nil {
			return err
		}
		if err := s.migrateV7ToV8(ctx); err != nil {
			return err
		}
		return s.migrateV8ToCurrent(ctx)

	case schemaVersionV4:
		// v4 and v5 hold the same tables, so the table check cannot tell them
		// apart and the stamped version is the only distinction. That is
		// correct rather than a gap: an index-only migration has nothing else
		// to detect.
		if err := s.requireTables(ctx, schemaVersionV4, schemaTablesV4); err != nil {
			return err
		}
		if err := s.migrateV4ToV5(ctx); err != nil {
			return err
		}
		if err := s.migrateV5ToV6(ctx); err != nil {
			return err
		}
		if err := s.migrateV6ToV7(ctx); err != nil {
			return err
		}
		if err := s.migrateV7ToV8(ctx); err != nil {
			return err
		}
		return s.migrateV8ToCurrent(ctx)

	default:
		// No path from anything else. Newer is refused too: this binary
		// cannot know what a future schema means.
		return fmt.Errorf("%w: database reports version %d, this build supports %d",
			ErrStoreSchemaVersion, version, SchemaVersion)
	}
}

// requireTables refuses a version claim the schema does not actually back.
//
// A version row is a claim, not proof. A partial restore or a manual DROP can
// leave metadata saying v2 beside a schema missing tables, and accepting it
// moves the failure from open to the first write. Nothing is recreated: there
// is no repair migration, and rebuilding one table would discard whatever
// else went missing with it.
func (s *SQLiteStore) requireTables(ctx context.Context, version int, required []string) error {
	present, err := s.tablesPresent(ctx)
	if err != nil {
		return err
	}
	var missing []string
	for _, name := range required {
		if !slices.Contains(present, name) {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf(
			"%w: schema reports version %d but required tables are missing: %v",
			ErrStoreSchemaVersion, version, missing)
	}
	return nil
}

// migrateV1ToV2 adds the ingest cursor table and stamps version 2.
//
// Both in one transaction, so a failure leaves a readable v1 rather than a
// half-stamped hybrid — the same fail-closed discipline initialization uses.
// Existing rows are not touched: the migration adds a table and changes a
// number, and every project, agent, candidate, run and piece of evidence is
// preserved exactly.
//
// Runs that already hold evidence get no cursor row here. Their sequence is
// derived from the aggregate's record count on first read, because one ingest
// is one record — and no digest is invented for a record this code never saw.
func (s *SQLiteStore) migrateV1ToV2(ctx context.Context) error {
	if err := s.migrateV1ToV2Once(ctx); err != nil {
		// A racing opener can make *any* statement here fail — a locked
		// database, or the table another opener just created — not only the
		// commit. So recovery cannot key on which step failed, and must not
		// key on a driver's English error text either.
		//
		// The durable schema decides instead: if a complete, valid v2 now
		// exists, somebody else finished the migration and this opener is
		// done. Anything else keeps the original error. One inspection, no
		// loop, and the transaction is already rolled back before it runs —
		// the store holds a single connection, so verifying inside the
		// transaction would deadlock against itself.
		//
		// A racing opener may have completed v1→v2, or carried the database
		// further still behind this one. Any of those is "somebody else
		// finished the step this opener was taking".
		if s.migrationRaceRecovered(ctx, schemaVersionV2) {
			return nil
		}
		return err
	}
	return nil
}

func (s *SQLiteStore) migrateV1ToV2Once(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: migrate schema v1 to v2: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	if _, err := tx.ExecContext(ctx, ingestStateTableStatement()); err != nil {
		return fmt.Errorf("platform: migrate schema v1 to v2: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE `+tableSchemaVersion+` SET version = ? WHERE id = 1`, schemaVersionV2); err != nil {
		return fmt.Errorf("platform: migrate schema v1 to v2: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: migrate schema v1 to v2: %w", err)
	}
	return nil
}

// migrateV2ToV3 adds the environment registry and backfills what history
// already references.
//
// One transaction, so a failure leaves a readable v2 rather than a
// half-stamped hybrid — the same discipline migrateV1ToV2 uses. Existing rows
// are not touched: this adds a table, fills it from what runs already say,
// and changes a number.
//
// The backfill is the point. Schema 2 had no registry, so every environment
// a run ever named exists only as a string on that run; creating the registry
// without them would make every historical ref unresolvable and would refuse
// the next run against an environment that has been in use for months. Each
// distinct (project, environment) reachable through runs → candidates →
// agents becomes an environment named after itself, active, and **unranked** —
// inventing a promotion order here would be inventing the one thing task 065
// deliberately makes an operator choose.
//
// The creation cap does not apply. A valid v2 database may hold a project
// whose runs reference far more than maxProjectEnvironments distinct
// environments, and discarding the excess would orphan the evidence that
// names it. The cap governs what may be created from here; it is not a claim
// about what a project already contains.
func (s *SQLiteStore) migrateV2ToV3(ctx context.Context) error {
	if err := s.migrateV2ToV3Once(ctx); err != nil {
		// Same racing-opener recovery as v1→v2: the durable schema decides,
		// never a driver's error text.
		if s.migrationRaceRecovered(ctx, schemaVersionV3) {
			return nil
		}
		return err
	}
	return nil
}

// migrationRaceRecovered reports whether another opener already carried the
// database to at least this step, with a schema that actually backs the
// number it claims.
//
// A step failing because a concurrent opener did the work is not a failure;
// a step failing because the disk is damaged is. The durable schema is what
// distinguishes them, never a driver's error text — and a version claim with
// missing tables is damage whichever opener wrote it.
func (s *SQLiteStore) migrationRaceRecovered(ctx context.Context, atLeast int) bool {
	version, err := s.storedSchemaVersion(ctx)
	if err != nil || version < atLeast {
		return false
	}
	tables, known := schemaTablesByVersion[version]
	if !known {
		// A version with no table list is not a version this binary can
		// vouch for, whoever wrote it. Fail closed and keep the original
		// error.
		return false
	}
	return s.requireTables(ctx, version, tables) == nil
}

func (s *SQLiteStore) migrateV2ToV3Once(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: migrate schema v2 to v3: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	if _, err := tx.ExecContext(ctx, environmentsTableStatement()); err != nil {
		return fmt.Errorf("platform: migrate schema v2 to v3: %w", err)
	}
	if _, err := tx.ExecContext(ctx, backfillEnvironmentsStatement()); err != nil {
		return fmt.Errorf("platform: migrate schema v2 to v3: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE `+tableSchemaVersion+` SET version = ? WHERE id = 1`,
		schemaVersionV3); err != nil {
		return fmt.Errorf("platform: migrate schema v2 to v3: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: migrate schema v2 to v3: %w", err)
	}
	return nil
}

// migrateV3ToV4 adds the promotion history.
//
// One transaction, matching every earlier step's failure discipline: a
// failure leaves a readable v3 rather than a half-stamped hybrid.
//
// **No backfill, deliberately.** A schema-3 database recorded no promotion
// decisions, because no promotion decision could be made. Synthesizing one
// from historical evaluation runs would fabricate an audit record — inventing
// a decision nobody made, a set of limits nobody chose and a moment nothing
// happened at — which is the one thing an audit history must never contain.
// An existing database migrates to an empty promotion history, which is the
// accurate answer.
func (s *SQLiteStore) migrateV3ToV4(ctx context.Context) error {
	if err := s.migrateV3ToV4Once(ctx); err != nil {
		if s.migrationRaceRecovered(ctx, schemaVersionV4) {
			return nil
		}
		return err
	}
	return nil
}

// migrateV4ToV5 adds the three child-collection indexes task 074 reads
// through, and nothing else.
//
// Index-only, which makes it the first migration in this schema that changes
// no table and no row. That is deliberate and is the property its tests
// assert: a v4 database's every stored value must be byte-identical
// afterwards, and no project, agent, candidate, run or promotion may appear
// that nobody created. A schema change is not a source of platform state.
func (s *SQLiteStore) migrateV4ToV5(ctx context.Context) error {
	if err := s.migrateV4ToV5Once(ctx); err != nil {
		// schemaVersionV5, not SchemaVersion: every step recovers against the
		// version *it* produces. Checking the current version here would make a
		// loser of the v4-to-v5 race wait for a winner that has not reached v6
		// yet, and report the transient conflict as a failed open.
		if s.migrationRaceRecovered(ctx, schemaVersionV5) {
			return nil
		}
		return err
	}
	return nil
}

func (s *SQLiteStore) migrateV4ToV5Once(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: migrate schema v4 to v5: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	for _, statement := range v5IndexStatements() {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("platform: migrate schema v4 to v5: %w", err)
		}
	}
	// Literal schemaVersionV5, not SchemaVersion. They were the same number when
	// this migration was written; schema 6 made them different, and a step that
	// stamped the *current* version would mark a v5 database as fully migrated
	// while skipping every later step.
	if _, err := tx.ExecContext(ctx,
		`UPDATE `+tableSchemaVersion+` SET version = ? WHERE id = 1`,
		schemaVersionV5); err != nil {
		return fmt.Errorf("platform: migrate schema v4 to v5: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: migrate schema v4 to v5: %w", err)
	}
	return nil
}

// migrateV5ToV6 adds the operational aggregate columns and stamps version 6.
//
// Task 084. Additive: nine columns on one table, no table created, no row
// deleted, and nothing rewritten except the two "nothing was observed" counters
// for rows that already existed — see operationalBackfillStatement for why that
// backfill is the honest resting value rather than the DEFAULT '0'.
func (s *SQLiteStore) migrateV5ToV6(ctx context.Context) error {
	if err := s.migrateV5ToV6Once(ctx); err != nil {
		// schemaVersionV6, not SchemaVersion: every step recovers against the
		// version *it* produces. While v6 was the newest these were the same
		// number, and v7 is where they stop being — a racing opener that had
		// reached v6 would otherwise fail a recovery that had in fact
		// succeeded. The same trap migrateV1ToV2 documents.
		if s.migrationRaceRecovered(ctx, schemaVersionV6) {
			return nil
		}
		return err
	}
	return nil
}

func (s *SQLiteStore) migrateV5ToV6Once(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: migrate schema v5 to v6: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	for _, column := range operationalColumnDDL("TEXT") {
		if _, err := tx.ExecContext(ctx,
			`ALTER TABLE `+tableAggregates+` ADD COLUMN `+column); err != nil {
			return fmt.Errorf("platform: migrate schema v5 to v6: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, operationalBackfillStatement(tableAggregates)); err != nil {
		return fmt.Errorf("platform: migrate schema v5 to v6: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE `+tableSchemaVersion+` SET version = ? WHERE id = 1`,
		schemaVersionV6); err != nil {
		return fmt.Errorf("platform: migrate schema v5 to v6: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: migrate schema v5 to v6: %w", err)
	}
	return nil
}

// migrateV6ToV7 adds per-observation history, task 067.
//
// **It adds an empty history and invents nothing.** A schema-6 database's runs
// have aggregates and behavior snapshots and no observations, and there is no
// honest way to reconstruct one: the aggregate is a reduction, and a
// synthesized row would be a decision nobody recorded. The same reasoning task
// 066 applied when its migration declined to synthesize promotions from old
// evaluations.
//
// The absence is what makes those runs detectable afterwards. A run with
// records and no history row reports ObservationHistoryUnavailable, which is a
// different statement from "retained nothing" and is the whole reason the
// history row is a row rather than a column default.
func (s *SQLiteStore) migrateV6ToV7(ctx context.Context) error {
	if err := s.migrateV6ToV7Once(ctx); err != nil {
		// schemaVersionV7, not SchemaVersion: every step recovers against the
		// version it produces, and v8 is where the two stop being equal.
		if s.migrationRaceRecovered(ctx, schemaVersionV7) {
			return nil
		}
		return err
	}
	return nil
}

func (s *SQLiteStore) migrateV6ToV7Once(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: migrate schema v6 to v7: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	for _, statement := range observationSchemaStatements("TEXT", "REAL") {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("platform: migrate schema v6 to v7: %w", err)
		}
	}
	// Literal schemaVersionV7: stamping the current version here would mark a
	// v6 database fully migrated while skipping v8's columns.
	if _, err := tx.ExecContext(ctx,
		`UPDATE `+tableSchemaVersion+` SET version = ? WHERE id = 1`,
		schemaVersionV7); err != nil {
		return fmt.Errorf("platform: migrate schema v6 to v7: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: migrate schema v6 to v7: %w", err)
	}
	return nil
}

// migrateV7ToV8 adds the optional counted-change gate columns to the promotion
// history, issue 131.
//
// **It invents no check outcome.** A schema-7 promotion was decided before
// max_added_behavior_changes existed, so nobody supplied the limit and no
// check ran. Every existing row reads back with the check `not_recorded` —
// the column default, which states when the row was written rather than what
// a check concluded — and a NULL threshold, actual, flag and counting
// context. Backfilling a zero threshold, or a passed flag, would record a
// decision nobody made, exactly the fabrication migrateV3ToV4 refused. The
// stored verdict and outcome are untouched.
func (s *SQLiteStore) migrateV7ToV8(ctx context.Context) error {
	if err := s.migrateV7ToV8Once(ctx); err != nil {
		if s.migrationRaceRecovered(ctx, schemaVersionV8) {
			return nil
		}
		return err
	}
	return nil
}

func (s *SQLiteStore) migrateV7ToV8Once(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: migrate schema v7 to v8: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	for _, statement := range promotionChangeGateColumnStatements("TEXT") {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("platform: migrate schema v7 to v8: %w", err)
		}
	}
	// Literal schemaVersionV8: stamping the current version here would mark a
	// v7 database fully migrated while skipping v9's tables.
	if _, err := tx.ExecContext(ctx,
		`UPDATE `+tableSchemaVersion+` SET version = ? WHERE id = 1`,
		schemaVersionV8); err != nil {
		return fmt.Errorf("platform: migrate schema v7 to v8: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: migrate schema v7 to v8: %w", err)
	}
	return nil
}

// migrateV8ToV9 adds task 078's scenario executions: two new tables, empty.
//
// **It invents no execution.** Every evaluation run a schema-8 database holds
// was created outside any persisted scenario execution — task 078's first
// slice ran its repetitions and recorded nothing about them — so there is no
// execution to reconstruct, and grouping existing runs into one by their
// identifiers' shape would assert a scenario, an N and a reference side that
// nobody recorded. Existing data is untouched. `--reference last` against a
// migrated database finds nothing until an execution completes on it.
// migrateV8ToCurrent is every step from v8 forward, so each older chain ends
// in one call rather than repeating the tail.
func (s *SQLiteStore) migrateV8ToCurrent(ctx context.Context) error {
	if err := s.migrateV8ToV9(ctx); err != nil {
		return err
	}
	if err := s.migrateV9ToV10(ctx); err != nil {
		return err
	}
	return s.migrateV10ToCurrent(ctx)
}

// migrateV10ToCurrent is every step from v10 forward.
func (s *SQLiteStore) migrateV10ToCurrent(ctx context.Context) error {
	if err := s.migrateV10ToV11(ctx); err != nil {
		return err
	}
	return s.migrateV11ToCurrent(ctx)
}

// migrateV11ToCurrent is every step from v11 forward.
func (s *SQLiteStore) migrateV11ToCurrent(ctx context.Context) error {
	if err := s.migrateV11ToV12(ctx); err != nil {
		return err
	}
	return s.migrateV12ToCurrent(ctx)
}

// migrateV12ToCurrent is every step from v12 forward.
func (s *SQLiteStore) migrateV12ToCurrent(ctx context.Context) error {
	if err := s.migrateV12ToV13(ctx); err != nil {
		return err
	}
	return s.migrateV13ToCurrent(ctx)
}

// migrateV13ToCurrent is every step from v13 forward.
func (s *SQLiteStore) migrateV13ToCurrent(ctx context.Context) error {
	if err := s.migrateV13ToV14(ctx); err != nil {
		return err
	}
	return s.migrateV14ToV15(ctx)
}

func (s *SQLiteStore) migrateV8ToV9(ctx context.Context) error {
	if err := s.migrateV8ToV9Once(ctx); err != nil {
		if s.migrationRaceRecovered(ctx, schemaVersionV9) {
			return nil
		}
		return err
	}
	return nil
}

func (s *SQLiteStore) migrateV8ToV9Once(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: migrate schema v8 to v9: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	for _, statement := range scenarioExecutionSchemaStatements("TEXT", "INTEGER") {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("platform: migrate schema v8 to v9: %w", err)
		}
	}
	// Literal schemaVersionV9: v10's recency keys follow in their own step.
	if _, err := tx.ExecContext(ctx,
		`UPDATE `+tableSchemaVersion+` SET version = ? WHERE id = 1`,
		schemaVersionV9); err != nil {
		return fmt.Errorf("platform: migrate schema v8 to v9: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: migrate schema v8 to v9: %w", err)
	}
	return nil
}

// migrateV9ToV10 adds task 101's recency keys: two columns, three indexes,
// and a backfill of every existing run and execution from the time it already
// stores. Nothing is invented — a key is a re-encoding of a stored timestamp.
func (s *SQLiteStore) migrateV9ToV10(ctx context.Context) error {
	if err := s.migrateV9ToV10Once(ctx); err != nil {
		if s.migrationRaceRecovered(ctx, schemaVersionV10) {
			return nil
		}
		return err
	}
	return nil
}

func (s *SQLiteStore) migrateV9ToV10Once(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: migrate schema v9 to v10: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	for _, statement := range recencySchemaStatements("TEXT") {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("platform: migrate schema v9 to v10: %w", err)
		}
	}
	exec := func(ctx context.Context, query string, args ...any) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}
	if err := recencyBackfill(ctx, sqlQuerier{tx}, exec); err != nil {
		return err
	}
	// Literal schemaVersionV10: v11's operational columns follow in their own
	// step.
	if _, err := tx.ExecContext(ctx,
		`UPDATE `+tableSchemaVersion+` SET version = ? WHERE id = 1`,
		schemaVersionV10); err != nil {
		return fmt.Errorf("platform: migrate schema v9 to v10: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: migrate schema v9 to v10: %w", err)
	}
	return nil
}

// migrateV10ToV11 adds task 087's per-behavior operational columns and marks
// every existing behavior's operational evidence as not recorded: those fields
// did not exist when it was observed, so zero would be a claim nobody measured.
func (s *SQLiteStore) migrateV10ToV11(ctx context.Context) error {
	if err := s.migrateV10ToV11Once(ctx); err != nil {
		if s.migrationRaceRecovered(ctx, schemaVersionV11) {
			return nil
		}
		return err
	}
	return nil
}

func (s *SQLiteStore) migrateV10ToV11Once(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: migrate schema v10 to v11: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	for _, statement := range behaviorOperationalSchemaStatements("TEXT") {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("platform: migrate schema v10 to v11: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, behaviorOperationalBackfillStatement()); err != nil {
		return fmt.Errorf("platform: migrate schema v10 to v11: %w", err)
	}
	// Literal schemaVersionV11: v12's provenance columns follow in their own
	// step.
	if _, err := tx.ExecContext(ctx,
		`UPDATE `+tableSchemaVersion+` SET version = ? WHERE id = 1`,
		schemaVersionV11); err != nil {
		return fmt.Errorf("platform: migrate schema v10 to v11: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: migrate schema v10 to v11: %w", err)
	}
	return nil
}

// migrateV11ToV12 adds task 086's scenario provenance columns. No backfill:
// NULL is "not recorded", which is exactly what is known about an execution
// begun before them — never an empty digest.
func (s *SQLiteStore) migrateV11ToV12(ctx context.Context) error {
	if err := s.migrateV11ToV12Once(ctx); err != nil {
		if s.migrationRaceRecovered(ctx, schemaVersionV12) {
			return nil
		}
		return err
	}
	return nil
}

func (s *SQLiteStore) migrateV11ToV12Once(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: migrate schema v11 to v12: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	for _, statement := range scenarioProvenanceSchemaStatements() {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("platform: migrate schema v11 to v12: %w", err)
		}
	}
	// Literal schemaVersionV12: v13's fidelity counts follow in their own step.
	if _, err := tx.ExecContext(ctx,
		`UPDATE `+tableSchemaVersion+` SET version = ? WHERE id = 1`,
		schemaVersionV12); err != nil {
		return fmt.Errorf("platform: migrate schema v11 to v12: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: migrate schema v11 to v12: %w", err)
	}
	return nil
}

// migrateV12ToV13 adds task 081's per-behavior fidelity counts and marks every
// existing behavior's fidelity and layer as unrecorded: neither was stored
// when it was observed, and nothing retained them since.
func (s *SQLiteStore) migrateV12ToV13(ctx context.Context) error {
	if err := s.migrateV12ToV13Once(ctx); err != nil {
		if s.migrationRaceRecovered(ctx, schemaVersionV13) {
			return nil
		}
		return err
	}
	return nil
}

func (s *SQLiteStore) migrateV12ToV13Once(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: migrate schema v12 to v13: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	for _, statement := range behaviorFidelitySchemaStatements("TEXT") {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("platform: migrate schema v12 to v13: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, behaviorFidelityBackfillStatement()); err != nil {
		return fmt.Errorf("platform: migrate schema v12 to v13: %w", err)
	}
	// Literal schemaVersionV13: v14's gate snapshot follows in its own step.
	if _, err := tx.ExecContext(ctx,
		`UPDATE `+tableSchemaVersion+` SET version = ? WHERE id = 1`,
		schemaVersionV13); err != nil {
		return fmt.Errorf("platform: migrate schema v12 to v13: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: migrate schema v12 to v13: %w", err)
	}
	return nil
}

// migrateV13ToV14 adds task 107's gate snapshot column and backfills nothing:
// an execution completed before it reads not_recorded, because no gate result
// was kept when it completed and none can be re-derived honestly now.
func (s *SQLiteStore) migrateV13ToV14(ctx context.Context) error {
	if err := s.migrateV13ToV14Once(ctx); err != nil {
		if s.migrationRaceRecovered(ctx, schemaVersionV14) {
			return nil
		}
		return err
	}
	return nil
}

func (s *SQLiteStore) migrateV13ToV14Once(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: migrate schema v13 to v14: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	for _, statement := range scenarioGateSchemaStatements() {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("platform: migrate schema v13 to v14: %w", err)
		}
	}
	// Literal schemaVersionV14: v15's runner facts follow in their own step.
	if _, err := tx.ExecContext(ctx,
		`UPDATE `+tableSchemaVersion+` SET version = ? WHERE id = 1`,
		schemaVersionV14); err != nil {
		return fmt.Errorf("platform: migrate schema v13 to v14: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: migrate schema v13 to v14: %w", err)
	}
	return nil
}

// migrateV14ToV15 adds the runner's CLI version and reference mode (task 107,
// D14) and backfills nothing: an execution begun before it reads
// not_recorded, because neither was kept when it began.
func (s *SQLiteStore) migrateV14ToV15(ctx context.Context) error {
	if err := s.migrateV14ToV15Once(ctx); err != nil {
		if s.migrationRaceRecovered(ctx, SchemaVersion) {
			return nil
		}
		return err
	}
	return nil
}

func (s *SQLiteStore) migrateV14ToV15Once(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: migrate schema v14 to v15: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	for _, statement := range scenarioProducerSchemaStatements() {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("platform: migrate schema v14 to v15: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE `+tableSchemaVersion+` SET version = ? WHERE id = 1`,
		SchemaVersion); err != nil {
		return fmt.Errorf("platform: migrate schema v14 to v15: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: migrate schema v14 to v15: %w", err)
	}
	return nil
}

func (s *SQLiteStore) migrateV3ToV4Once(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: migrate schema v3 to v4: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	for _, statement := range []string{
		promotionsTableStatement(),
		promotionsIndexStatement(),
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("platform: migrate schema v3 to v4: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE `+tableSchemaVersion+` SET version = ? WHERE id = 1`,
		schemaVersionV4); err != nil {
		return fmt.Errorf("platform: migrate schema v3 to v4: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: migrate schema v3 to v4: %w", err)
	}
	return nil
}

// promotionsTableStatement is v4's only table, kept separate so the v3 → v4
// migration applies exactly this and nothing else.
//
// Thirty columns, every one a bounded scalar. The gate result is stored as
// explicit columns rather than a JSON blob: a serialized value is a schema the
// database cannot check and a migration cannot see, and this one is historical
// audit evidence that has to survive every future change to how a gate is
// computed.
//
// Foreign keys to project and both candidates, which are ControlStore entities
// in the same capability and are never deleted. **No** foreign key to either
// run: those are EvaluationStore entities, and task 065 refused the mirror
// constraint for the same reason — a constraint there would make a historical
// decision unloadable if the referenced row ever became unreachable, and a
// record that stops loading is worse than a dangling reference it can report.
func promotionsTableStatement() string {
	return `CREATE TABLE ` + tablePromotions + ` (
		id                              TEXT PRIMARY KEY,
		project_id                      TEXT NOT NULL REFERENCES ` + tableProjects + `(id),
		candidate_id                    TEXT NOT NULL REFERENCES ` + tableCandidates + `(id),
		reference_candidate_id          TEXT NOT NULL REFERENCES ` + tableCandidates + `(id),

		reference_run_id                TEXT NOT NULL,
		candidate_run_id                TEXT NOT NULL,

		source_environment_ref          TEXT NOT NULL,
		source_environment_rank         INTEGER NOT NULL,
		source_environment_revision     TEXT NOT NULL,

		target_environment_ref          TEXT NOT NULL,
		target_environment_rank         INTEGER NOT NULL,
		target_environment_revision     TEXT NOT NULL,

		max_added_behaviors             TEXT NOT NULL,
		max_block_decisions             TEXT NOT NULL,
		max_critical_risk_observations  TEXT NOT NULL,

		gate_reference_evidence_actual  TEXT NOT NULL,
		gate_reference_evidence_minimum TEXT NOT NULL,
		gate_reference_evidence_passed  INTEGER NOT NULL,
		gate_candidate_evidence_actual  TEXT NOT NULL,
		gate_candidate_evidence_minimum TEXT NOT NULL,
		gate_candidate_evidence_passed  INTEGER NOT NULL,
		gate_added_behaviors_actual     TEXT NOT NULL,
		gate_added_behaviors_passed     INTEGER NOT NULL,
		gate_block_decisions_actual     TEXT NOT NULL,
		gate_block_decisions_passed     INTEGER NOT NULL,
		gate_critical_risk_actual       TEXT NOT NULL,
		gate_critical_risk_passed       INTEGER NOT NULL,
		gate_verdict                    TEXT NOT NULL,

		outcome                         TEXT NOT NULL,
		decided_at                      TEXT NOT NULL
	)`
}

// promotionsIndexStatement supports the one query that is not a primary-key
// lookup.
//
// `WHERE project_id = ? AND id > ? ORDER BY id LIMIT ?` is a range scan along
// (project_id, id) in its own order. The primary key is `id` alone, because
// promotion identity is global, so unlike platform_environments the scan is
// not free from it. No index on candidate_id, decided_at or outcome: no query
// reads them.
func promotionsIndexStatement() string {
	return `CREATE INDEX ` + indexPromotionsByProject +
		` ON ` + tablePromotions + ` (project_id, id)`
}

// backfillEnvironmentsStatement derives the registry from history.
//
// Written once and used by both backends: the join is the same shape in both
// dialects, and two copies of "which environments did history reference" is
// exactly where they would drift. DISTINCT does the deduplication, so one
// environment used by a thousand runs is one row, and the same ref under two
// projects is two rows — identity is the pair.
//
// The rank is CAST(NULL AS INTEGER) rather than a bare NULL because PostgreSQL
// types an untyped NULL in a SELECT list as text and then refuses to insert it
// into an integer column. SQLite is indifferent, so the cast that one backend
// requires is what keeps the statement genuinely shared.
func backfillEnvironmentsStatement() string {
	return `INSERT INTO ` + tableEnvironments + `
	            (project_id, ref, name, rank, status, revision)
	        SELECT DISTINCT a.project_id, r.environment, r.environment,
	               CAST(NULL AS INTEGER), '` + string(EnvironmentActive) + `', 1
	        FROM ` + tableRuns + ` r
	        JOIN ` + tableCandidates + ` c ON c.id = r.candidate_id
	        JOIN ` + tableAgents + ` a ON a.id = c.agent_id`
}

func (s *SQLiteStore) tablesPresent(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("platform: inspect schema: %w", err)
	}
	defer rows.Close()

	var present []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("platform: inspect schema: %w", err)
		}
		if slices.Contains(schemaTables, name) {
			present = append(present, name)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("platform: inspect schema: %w", err)
	}
	return present, nil
}

// schemaVersionV1 is task 057's schema: everything v2 has except the ingest
// cursor table. Named so the migration path reads as a version, not a number.
const schemaVersionV1 = 1

// schemaVersionV2 is task 058's schema: everything v3 has except the
// environment registry.
const schemaVersionV2 = 2

// schemaVersionV3 is task 065's schema: everything v4 has except the
// promotion history.
const schemaVersionV3 = 3

// schemaVersionV4 is task 066's schema: every table v5 has.
//
// v5 adds no table — only the three child-collection indexes task 074 needs —
// so v4 and v5 are indistinguishable by table set and are told apart by the
// stamped version alone. That is why schemaTablesByVersion maps both to the
// same list rather than to two that happen to be equal.
const schemaVersionV4 = 4

// schemaVersionV5 is the version task 074 left behind, before schema 6 added
// the operational aggregate columns.
const schemaVersionV5 = 5

// schemaVersionV6 is task 084's schema: the operational aggregate columns, and
// the last version before per-observation history existed.
//
// v4, v5 and v6 hold the same tables — v5 added indexes and v6 added columns —
// so all three are told apart by the stamped version alone. v7 is the first
// step since v4 to add a table, which is what makes a schema-6 database
// detectable as one whose runs have no retained history.
const schemaVersionV6 = 6

// schemaVersionV7 is task 067's schema: per-observation history, and the last
// version before issue 131 added the optional counted-change gate columns to
// the promotion history.
//
// v7 and v8 hold the same tables — v8 adds columns only — so they are told
// apart by the stamped version alone, the way v4, v5 and v6 are.
const schemaVersionV7 = 7

// schemaVersionV8 is issue 131's schema, the last version before task 078's
// scenario executions. v9 adds two tables, so a v8 database is told apart from
// a current one by its table set as well as its stamp.
const schemaVersionV8 = 8

// schemaTablesV1 is what a complete v1 database holds.
var schemaTablesV1 = []string{
	tableSchemaVersion, tableProjects, tableAgents, tableCandidates,
	tableRuns, tableAggregates, tableSnapshots, tableEntries,
}

// schemaTablesV2 is what a complete v2 database holds.
var schemaTablesV2 = append(append([]string{}, schemaTablesV1...), tableIngestState)

// schemaTablesV3 is what a complete v3 database holds.
var schemaTablesV3 = append(append([]string{}, schemaTablesV2...), tableEnvironments)

// schemaTablesV4 is what a complete v4 database holds — the same tables v5 and
// v6 do, because v5's migration adds only indexes and v6's adds only columns.
//
// Built from schemaTablesV3 rather than aliasing schemaTables, which is what it
// used to do. That alias was correct only while v4 was the newest table set: v7
// adds two tables, and an alias would have made a v4 database appear to require
// them.
var schemaTablesV4 = append(append([]string{}, schemaTablesV3...), tablePromotions)

// schemaTablesV6 is what a complete v6 database holds: still v4's tables.
var schemaTablesV6 = schemaTablesV4

// schemaTablesV7 is what a complete v7 database holds: v6's tables and task
// 067's two, which is also every table v8 holds.
var schemaTablesV7 = append(append([]string{}, schemaTablesV6...),
	tableObservations, tableObservationHistory)

// schemaTablesV8 is what a complete v8 database holds: v7's tables, because
// v8 added columns only.
var schemaTablesV8 = schemaTablesV7

// schemaTablesV9 is what a complete v9 database holds: v8's tables and task
// 078's two scenario execution tables.
var schemaTablesV9 = append(append([]string{}, schemaTablesV8...),
	tableScenarioExecutions, tableScenarioRepetitions)

// schemaTablesV10 is what a complete v10 database holds: v9's tables, because
// v10 added columns and indexes only.
var schemaTablesV10 = schemaTablesV9

// schemaTablesV11 is what a complete v11 database holds: v10's tables, because
// v11 added columns to the behavior entry table only (task 087).
var schemaTablesV11 = schemaTablesV10

// schemaTablesV12 is what a complete v12 database holds: v11's tables, because
// v12 added columns to the scenario execution table only (task 086).
var schemaTablesV12 = schemaTablesV11

// schemaTablesV13 is what a complete v13 database holds: v12's tables, because
// v13 added a column to the behavior entry table only (task 081).
var schemaTablesV13 = schemaTablesV12

// schemaTablesV14 is what a complete v14 database holds: v13's tables, because
// v14 added a column to the scenario execution table only (task 107).
var schemaTablesV14 = schemaTablesV13

// schemaTablesV15 is what a complete v15 database holds: v14's tables, because
// v15 added columns to the scenario execution table only (task 107, D14).
var schemaTablesV15 = schemaTablesV14

// schemaTablesByVersion maps every schema version this binary can recognize to
// the tables a complete database at that version holds.
//
// A map rather than a switch in each caller, because the switch is what broke:
// migrateV1ToV2's racing-opener recovery listed v2 and "SchemaVersion", which
// was 3 at the time and silently stopped covering 3 the moment v4 landed — an
// opener that found a concurrently-migrated v3 database then matched no case
// and failed an open that had in fact succeeded. Every step now consults this
// one table, and TestSchemaTablesCoverEveryKnownVersion fails if a new version
// is added without an entry.
var schemaTablesByVersion = map[int][]string{
	schemaVersionV1: schemaTablesV1,
	schemaVersionV2: schemaTablesV2,
	schemaVersionV3: schemaTablesV3,
	schemaVersionV4: schemaTablesV4,
	// v5 and v6 hold the same tables as v4: v5 added indexes and v6 added
	// columns, and neither creates or drops a table. Mapped explicitly to the
	// same list rather than left out, because a version with no entry is one a
	// concurrent-open race cannot recover from. v7 is the first step since v4
	// that adds tables, so it is the first with a list of its own again.
	schemaVersionV5:  schemaTablesV4,
	schemaVersionV6:  schemaTablesV6,
	schemaVersionV7:  schemaTablesV7,
	schemaVersionV8:  schemaTablesV8,
	schemaVersionV9:  schemaTablesV9,
	schemaVersionV10: schemaTablesV10,
	schemaVersionV11: schemaTablesV11,
	schemaVersionV12: schemaTablesV12,
	schemaVersionV13: schemaTablesV13,
	schemaVersionV14: schemaTablesV14,
	SchemaVersion:    schemaTables,
}

func (s *SQLiteStore) storedSchemaVersion(ctx context.Context) (int, error) {
	var version int
	err := s.db.QueryRowContext(ctx,
		`SELECT version FROM `+tableSchemaVersion+` WHERE id = 1`).Scan(&version)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, fmt.Errorf("%w: version table holds no version row", ErrStoreSchemaVersion)
	case err != nil:
		return 0, fmt.Errorf("platform: read schema version: %w", err)
	}
	return version, nil
}

// createSchema creates every table and stamps the version in one transaction,
// so a failure cannot leave tables present with metadata absent — exactly the
// ambiguous state migrate refuses to adopt.
func (s *SQLiteStore) createSchema(ctx context.Context) error {
	if err := s.createSchemaOnce(ctx); err != nil {
		// A racing initializer can make any statement here fail — a locked
		// database, or a table another opener just created — not only the
		// commit. So recovery cannot key on which step failed, and must not
		// key on a driver's English error text either.
		//
		// The durable state decides instead: if a complete, valid v1 schema
		// now exists, somebody else finished the job and this opener is done.
		// If it does not, the original error stands. One re-inspection, no
		// loop, and the transaction is already rolled back before it runs —
		// the store holds a single connection, so verifying while still
		// inside the transaction would deadlock against itself.
		if verifyErr := s.verifySchema(ctx); verifyErr == nil {
			return nil
		}
		return err
	}
	return nil
}

func (s *SQLiteStore) createSchemaOnce(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: create schema: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	for _, stmt := range schemaStatements() {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("platform: create schema: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO `+tableSchemaVersion+` (id, version) VALUES (1, ?)`,
		SchemaVersion); err != nil {
		return fmt.Errorf("platform: create schema: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: create schema: %w", err)
	}
	return nil
}

// schemaStatements is the whole schema.
//
// Counters are TEXT, not INTEGER. SQLite INTEGER is signed 64-bit and
// platform counters are uint64, so int64(value) would corrupt everything
// above MaxInt64 — silently, and only for large values. See uint64Text.
//
// Timestamps are RFC3339Nano TEXT, nullable where the domain allows a zero
// time. No column defaults to a database clock: every timestamp already
// exists on the value being stored.
func schemaStatements() []string {
	return append([]string{
		`CREATE TABLE ` + tableSchemaVersion + ` (
			id      INTEGER PRIMARY KEY CHECK (id = 1),
			version INTEGER NOT NULL
		)`,

		`CREATE TABLE ` + tableProjects + ` (
			id   TEXT PRIMARY KEY,
			name TEXT NOT NULL
		)`,

		`CREATE TABLE ` + tableAgents + ` (
			id         TEXT PRIMARY KEY,
			project_id TEXT NOT NULL REFERENCES ` + tableProjects + `(id),
			name       TEXT NOT NULL
		)`,

		`CREATE TABLE ` + tableCandidates + ` (
			id              TEXT PRIMARY KEY,
			agent_id        TEXT NOT NULL REFERENCES ` + tableAgents + `(id),
			label           TEXT NOT NULL,
			source_ref      TEXT NOT NULL,
			artifact_digest TEXT NOT NULL,
			model           TEXT NOT NULL,
			toolset_digest  TEXT NOT NULL,
			config_digest   TEXT NOT NULL
		)`,

		environmentsTableStatement(),

		`CREATE TABLE ` + tableRuns + ` (
			id                 TEXT PRIMARY KEY,
			candidate_id       TEXT NOT NULL REFERENCES ` + tableCandidates + `(id),
			environment        TEXT NOT NULL,
			behavioral_profile TEXT NOT NULL,
			status             TEXT NOT NULL,
			created_at         TEXT NOT NULL,
			started_at         TEXT,
			finished_at        TEXT,
			failure_reason     TEXT NOT NULL
		)`,

		`CREATE TABLE ` + tableAggregates + ` (
			run_id             TEXT PRIMARY KEY REFERENCES ` + tableRuns + `(id),
			candidate_id       TEXT NOT NULL,
			environment        TEXT NOT NULL,
			behavioral_profile TEXT NOT NULL,

			record_count      TEXT NOT NULL,
			first_observed_at TEXT,
			last_observed_at  TEXT,

			decision_allow            TEXT NOT NULL,
			decision_observe_only     TEXT NOT NULL,
			decision_alert            TEXT NOT NULL,
			decision_challenge        TEXT NOT NULL,
			decision_require_approval TEXT NOT NULL,
			decision_block            TEXT NOT NULL,

			risk_low      TEXT NOT NULL,
			risk_medium   TEXT NOT NULL,
			risk_high     TEXT NOT NULL,
			risk_critical TEXT NOT NULL,

			approval_unspecified  TEXT NOT NULL,
			approval_not_required TEXT NOT NULL,
			approval_required     TEXT NOT NULL,
			approval_approved     TEXT NOT NULL,
			approval_denied       TEXT NOT NULL,

			policy_matched_rule    TEXT NOT NULL,
			policy_matched_default TEXT NOT NULL,

			identity_confidence_count TEXT NOT NULL,
			identity_confidence_sum   REAL NOT NULL,
			identity_confidence_min   REAL NOT NULL,
			identity_confidence_max   REAL NOT NULL,

			anomaly_score_count TEXT NOT NULL,
			anomaly_score_sum   REAL NOT NULL,
			anomaly_score_min   REAL NOT NULL,
			anomaly_score_max   REAL NOT NULL,

			anomaly_confidence_count TEXT NOT NULL,
			anomaly_confidence_sum   REAL NOT NULL,
			anomaly_confidence_min   REAL NOT NULL,
			anomaly_confidence_max   REAL NOT NULL,

			trust_score_count TEXT NOT NULL,
			trust_score_sum   REAL NOT NULL,
			trust_score_min   REAL NOT NULL,
			trust_score_max   REAL NOT NULL,

			context_risk_count TEXT NOT NULL,
			context_risk_sum   REAL NOT NULL,
			context_risk_min   REAL NOT NULL,
			context_risk_max   REAL NOT NULL,

			` + strings.Join(operationalColumnDDL("TEXT"), ",\n\t\t\t") + `
		)`,

		`CREATE TABLE ` + tableSnapshots + ` (
			run_id             TEXT PRIMARY KEY REFERENCES ` + tableRuns + `(id),
			candidate_id       TEXT NOT NULL,
			environment        TEXT NOT NULL,
			behavioral_profile TEXT NOT NULL,
			observation_count  TEXT NOT NULL,
			distinct_count     INTEGER NOT NULL,
			complete           INTEGER NOT NULL
		)`,

		`CREATE TABLE ` + tableEntries + ` (
			run_id             TEXT NOT NULL REFERENCES ` + tableSnapshots + `(run_id),
			fingerprint_id     TEXT NOT NULL,
			actor_type         TEXT NOT NULL,
			operation_category TEXT NOT NULL,
			operation_name     TEXT NOT NULL,
			target_name        TEXT NOT NULL,
			target_category    TEXT NOT NULL,
			environment        TEXT NOT NULL,
			observations       TEXT NOT NULL,
			PRIMARY KEY (run_id, fingerprint_id)
		)`,

		ingestStateTableStatement(),

		promotionsTableStatement(),
		promotionsIndexStatement(),

		// v5: the child-collection indexes, listed last for the same reason
		// every other version's additions are — the migration that introduced
		// them applies exactly these, and a fresh database must end up
		// identical to a migrated one.
		agentsByProjectIndexStatement(),
		candidatesByAgentIndexStatement(),
		runsByCandidateIndexStatement(),

		// v7: per-observation history, task 067. Listed last for the same
		// reason every other version's additions are — the migration applies
		// exactly these, and a fresh database must end up identical to a
		// migrated one.
	}, append(observationSchemaStatements("TEXT", "REAL"),
		// v8: the optional counted-change gate columns, issue 131 — the
		// same ALTER statements the v7 -> v8 migration applies.
		append(promotionChangeGateColumnStatements("TEXT"),
			// v9: task 078's scenario executions, the statements the
			// v8 -> v9 migration applies.
			append(scenarioExecutionSchemaStatements("TEXT", "INTEGER"),
				// v10: task 101's recency keys and indexes, the statements
				// the v9 -> v10 migration applies.
				append(recencySchemaStatements("TEXT"),
					// v11: task 087's per-behavior operational columns,
					// the statements the v10 -> v11 migration applies.
					append(behaviorOperationalSchemaStatements("TEXT"),
						// v12: task 086's scenario provenance columns.
						append(scenarioProvenanceSchemaStatements(),
							// v13: task 081's per-behavior fidelity counts.
							append(behaviorFidelitySchemaStatements("TEXT"),
								// v14: task 107's gate snapshot.
								append(scenarioGateSchemaStatements(),
									// v15: the runner's CLI version and reference mode.
									scenarioProducerSchemaStatements()...)...)...)...)...)...)...)...)...)
}

// observationSchemaStatements is schema v7's whole addition, written once so
// the fresh schema and the v6 -> v7 migration cannot disagree about it.
//
// textType and realType carry the dialect difference and nothing else:
// PostgreSQL needs an explicit C collation on the text columns this schema
// orders and compares, and spells a float differently.
func observationSchemaStatements(textType, realType string) []string {
	return []string{
		`CREATE TABLE ` + tableObservations + ` (
			` + strings.Join(observationColumnDDL(textType, realType), ",\n\t\t\t") + `,
			PRIMARY KEY (run_id, sequence),
			FOREIGN KEY (run_id) REFERENCES ` + tableRuns + `(id)
		)`,

		// retained_count is a counter and is therefore TEXT, like every other
		// counter here. complete is INTEGER for the reason boolInt documents.
		//
		// The row's *existence* is load-bearing: a run with records and no row
		// here was ingested before this schema existed, and reporting it as an
		// empty complete history would be a fabricated historical fact.
		`CREATE TABLE ` + tableObservationHistory + ` (
			run_id         ` + textType + ` PRIMARY KEY REFERENCES ` + tableRuns + `(id),
			retained_count ` + textType + ` NOT NULL,
			complete       INTEGER NOT NULL
		)`,

		`CREATE INDEX ` + indexObservationsByFingerprint + ` ON ` + tableObservations +
			` (run_id, fingerprint_key, sequence)`,
		`CREATE INDEX ` + indexObservationsByTrace + ` ON ` + tableObservations +
			` (run_id, trace_key, sequence)`,
		`CREATE INDEX ` + indexObservationsBySession + ` ON ` + tableObservations +
			` (run_id, session_key, sequence)`,
	}
}

// The v5 index statements, written once so the fresh schema and the v4 → v5
// migration cannot disagree about them.
//
// Identical text on both backends: the indexed columns already carry
// COLLATE "C" in the PostgreSQL schema, so the index inherits byte ordering
// and needs no collation clause of its own. Writing one here would create a
// second collation spelling to keep in step with the column's, which is the
// drift these single definitions exist to prevent.
func agentsByProjectIndexStatement() string {
	return `CREATE INDEX ` + indexAgentsByProject +
		` ON ` + tableAgents + ` (project_id, id)`
}

func candidatesByAgentIndexStatement() string {
	return `CREATE INDEX ` + indexCandidatesByAgent +
		` ON ` + tableCandidates + ` (agent_id, id)`
}

func runsByCandidateIndexStatement() string {
	return `CREATE INDEX ` + indexRunsByCandidate +
		` ON ` + tableRuns + ` (candidate_id, id)`
}

// v5IndexStatements is the whole content of the v4 → v5 migration.
//
// Three indexes and a version stamp. No table, no column, no backfill, no data
// rewrite and no synthesized entity: task 074 adds a way to *read* the
// hierarchy that already exists, and a migration that invented a row would be
// fabricating platform state from a schema change.
func v5IndexStatements() []string {
	return []string{
		agentsByProjectIndexStatement(),
		candidatesByAgentIndexStatement(),
		runsByCandidateIndexStatement(),
	}
}

// environmentsTableStatement is the v3 table, written once so the fresh
// schema and the v2 migration cannot disagree about it.
//
// rank is the one nullable column and the one INTEGER that is not a boolean:
// the counters in this schema are TEXT because they can exceed MaxInt64 and
// must round-trip exactly, while a rank is a human-chosen 0..9999 and is the
// only value SQL here ever compares numerically. NULL means unranked, which
// is a different statement from rank 0.
//
// No foreign key from evaluation runs to this table. A run stores a ref and
// no project_id, so the composite cannot be expressed without denormalizing
// the hierarchy onto runs, and a foreign key would make a historical run
// unloadable if its environment ever became unreachable. Creation-time
// validation in ControlPlane is the enforcement point instead.
func environmentsTableStatement() string {
	return `CREATE TABLE ` + tableEnvironments + ` (
			project_id TEXT    NOT NULL REFERENCES ` + tableProjects + `(id),
			ref        TEXT    NOT NULL,
			name       TEXT    NOT NULL,
			rank       INTEGER,
			status     TEXT    NOT NULL,
			revision   INTEGER NOT NULL,
			PRIMARY KEY (project_id, ref)
		)`
}

// ingestStateTableStatement is schema v2's only addition, kept separate
// because the v1 -> v2 migration applies exactly this and nothing else.
//
// next_sequence is canonical uint64 text for the same reason every other
// counter here is: SQLite INTEGER is signed 64-bit. last_digest is hex
// SHA-256, empty when a migrated run has evidence whose digest was never
// recorded — nothing fabricates one.
func ingestStateTableStatement() string {
	return `CREATE TABLE ` + tableIngestState + ` (
			run_id        TEXT PRIMARY KEY REFERENCES ` + tableRuns + `(id),
			next_sequence TEXT NOT NULL,
			last_digest   TEXT NOT NULL
		)`
}

// ---------------------------------------------------------------------
// uint64 and time encoding
// ---------------------------------------------------------------------

// uint64Text encodes a counter as canonical base-10 text.
//
// Not int64(v): SQLite INTEGER is signed 64-bit, so that conversion silently
// corrupts every value above MaxInt64 — correct in small tests, wrong for
// large counters, which is the worst failure profile available.
func uint64Text(v uint64) string { return strconv.FormatUint(v, 10) }

// parseUint64Text reads a counter, rejecting anything this code would not
// have written. A value needing coercion was written by something else.
func parseUint64Text(field, s string) (uint64, error) {
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %s is not a canonical uint64: %q", ErrStoreCorrupt, field, preview(s))
	}
	// ParseUint accepts "007" and "+7"; neither is what FormatUint emits.
	if strconv.FormatUint(v, 10) != s {
		return 0, fmt.Errorf("%w: %s is not canonical: %q", ErrStoreCorrupt, field, preview(s))
	}
	return v, nil
}

// parseStoredBool decodes a stored flag, refusing anything this code would
// not have written.
//
// `complete == 1` would quietly turn a stored 2, -1 or 42 into false, which
// normalizes corruption into the safer-looking of two answers and loses the
// fact that the column was damaged at all. Completeness decides whether a
// snapshot may be compared, so it is not a field to guess at.
func parseStoredBool(field string, v int) (bool, error) {
	switch v {
	case 0:
		return false, nil
	case 1:
		return true, nil
	default:
		return false, fmt.Errorf("%w: %s is %d, expected 0 or 1", ErrStoreCorrupt, field, v)
	}
}

// timeText encodes a timestamp losslessly enough to preserve the instant,
// nanosecond precision, and the numeric zone offset.
//
// Deliberately not normalized to UTC: task 052 avoided that convention, and
// rewriting a caller's offset discards information it chose to record. The Go
// monotonic reading is process state and does not survive restart.
func timeText(t time.Time) string { return t.Format(time.RFC3339Nano) }

func parseTimeText(field, s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %s is not a valid timestamp: %q",
			ErrStoreCorrupt, field, preview(s))
	}
	return t, nil
}

// nullTimeText stores a zero time as NULL rather than as a sentinel string.
func nullTimeText(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return timeText(t)
}

func parseNullTimeText(field string, s sql.NullString) (time.Time, error) {
	if !s.Valid {
		return time.Time{}, nil
	}
	return parseTimeText(field, s.String)
}

// ---------------------------------------------------------------------
// Control state
// ---------------------------------------------------------------------

// CreateProject stores a project. An existing id is ErrStoreAlreadyExists.
func (s *SQLiteStore) CreateProject(ctx context.Context, project Project) error {
	if project.ID() == "" {
		return fmt.Errorf("%w: project has no identity", ErrInvalidID)
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO `+tableProjects+` (id, name) VALUES (?, ?)`,
		string(project.ID()), project.Name())
	return s.writeError("project", string(project.ID()), err)
}

// Project loads a project by id.
func (s *SQLiteStore) Project(ctx context.Context, id ProjectID) (Project, error) {
	var name string
	err := s.db.QueryRowContext(ctx,
		`SELECT name FROM `+tableProjects+` WHERE id = ?`, string(id)).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return Project{}, fmt.Errorf("%w: project %s", ErrStoreNotFound, preview(string(id)))
	}
	if err != nil {
		return Project{}, fmt.Errorf("platform: load project: %w", err)
	}

	// Through the domain constructor, so stored rows face the same validation
	// a live value did rather than being trusted because they are stored.
	project, err := NewProject(id, name)
	if err != nil {
		return Project{}, fmt.Errorf("%w: project %s: %w", ErrStoreCorrupt, preview(string(id)), err)
	}
	return project, nil
}

// CreateAgent stores an agent. A missing project is ErrStoreNotFound.
func (s *SQLiteStore) CreateAgent(ctx context.Context, agent Agent) error {
	if agent.ID() == "" {
		return fmt.Errorf("%w: agent has no identity", ErrInvalidID)
	}
	if err := s.requireExists(ctx, tableProjects, "project", string(agent.ProjectID())); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO `+tableAgents+` (id, project_id, name) VALUES (?, ?, ?)`,
		string(agent.ID()), string(agent.ProjectID()), agent.Name())
	return s.writeError("agent", string(agent.ID()), err)
}

// Agent loads an agent by id.
func (s *SQLiteStore) Agent(ctx context.Context, id AgentID) (Agent, error) {
	var projectID, name string
	err := s.db.QueryRowContext(ctx,
		`SELECT project_id, name FROM `+tableAgents+` WHERE id = ?`, string(id)).
		Scan(&projectID, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return Agent{}, fmt.Errorf("%w: agent %s", ErrStoreNotFound, preview(string(id)))
	}
	if err != nil {
		return Agent{}, fmt.Errorf("platform: load agent: %w", err)
	}

	agent, err := NewAgent(id, ProjectID(projectID), name)
	if err != nil {
		return Agent{}, fmt.Errorf("%w: agent %s: %w", ErrStoreCorrupt, preview(string(id)), err)
	}
	return agent, nil
}

// CreateCandidate stores a candidate. A missing agent is ErrStoreNotFound.
//
// Never an upsert: the same CandidateID with a different artifact digest must
// not rewrite what a finished run was evaluated against.
func (s *SQLiteStore) CreateCandidate(ctx context.Context, candidate Candidate) error {
	if candidate.ID() == "" {
		return fmt.Errorf("%w: candidate has no identity", ErrInvalidID)
	}
	if err := s.requireExists(ctx, tableAgents, "agent", string(candidate.AgentID())); err != nil {
		return err
	}
	m := candidate.Metadata()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO `+tableCandidates+`
		 (id, agent_id, label, source_ref, artifact_digest, model, toolset_digest, config_digest)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		string(candidate.ID()), string(candidate.AgentID()),
		m.Label, m.SourceRef, m.ArtifactDigest, m.Model, m.ToolsetDigest, m.ConfigDigest)
	return s.writeError("candidate", string(candidate.ID()), err)
}

// Candidate loads a candidate by id.
func (s *SQLiteStore) Candidate(ctx context.Context, id CandidateID) (Candidate, error) {
	var agentID string
	var m CandidateMetadata
	err := s.db.QueryRowContext(ctx,
		`SELECT agent_id, label, source_ref, artifact_digest, model, toolset_digest, config_digest
		 FROM `+tableCandidates+` WHERE id = ?`, string(id)).
		Scan(&agentID, &m.Label, &m.SourceRef, &m.ArtifactDigest, &m.Model, &m.ToolsetDigest, &m.ConfigDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return Candidate{}, fmt.Errorf("%w: candidate %s", ErrStoreNotFound, preview(string(id)))
	}
	if err != nil {
		return Candidate{}, fmt.Errorf("platform: load candidate: %w", err)
	}

	candidate, err := NewCandidate(id, AgentID(agentID), m)
	if err != nil {
		return Candidate{}, fmt.Errorf("%w: candidate %s: %w", ErrStoreCorrupt, preview(string(id)), err)
	}
	return candidate, nil
}

// requireExists turns a missing parent into ErrStoreNotFound explicitly,
// rather than leaving it to a driver's foreign-key error string. The database
// constraint stays as defence; this is what produces a stable error.
func (s *SQLiteStore) requireExists(ctx context.Context, table, kind, id string) error {
	var one int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM `+table+` WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s %s", ErrStoreNotFound, kind, preview(id))
	}
	if err != nil {
		return fmt.Errorf("platform: verify %s: %w", kind, err)
	}
	return nil
}

// writeError maps a primary-key collision to ErrStoreAlreadyExists and a
// foreign-key violation to ErrStoreNotFound, without parsing driver text
// beyond the stable SQLite constraint markers.
func (s *SQLiteStore) writeError(kind, id string, err error) error {
	return sqliteWriteError(kind, id, err)
}

// sqliteWriteError maps SQLite's constraint text onto the shared sentinels.
//
// A free function because both the store and its transaction querier need it,
// and two copies of "which message means already exists" is where a duplicate
// would start reading as an internal failure.
func sqliteWriteError(kind, id string, err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "UNIQUE constraint failed"),
		strings.Contains(msg, "PRIMARY KEY constraint failed"):
		return fmt.Errorf("%w: %s %s", ErrStoreAlreadyExists, kind, preview(id))
	case strings.Contains(msg, "FOREIGN KEY constraint failed"):
		return fmt.Errorf("%w: %s %s references a missing parent", ErrStoreNotFound, kind, preview(id))
	}
	return fmt.Errorf("platform: store %s: %w", kind, err)
}

func (q sqlExecQuerier) writeError(kind, id string, err error) error {
	return sqliteWriteError(kind, id, err)
}

// ---------------------------------------------------------------------
// Environments
// ---------------------------------------------------------------------

// sqlExecQuerier adapts a database/sql transaction to environmentWriter.
type sqlExecQuerier struct{ tx *sql.Tx }

func (q sqlExecQuerier) queryRow(ctx context.Context, query string, args ...any) rowScanner {
	return q.tx.QueryRowContext(ctx, query, args...)
}

func (q sqlExecQuerier) noRows(err error) bool { return errors.Is(err, sql.ErrNoRows) }

func (q sqlExecQuerier) rebind(query string) string { return query }

func (q sqlExecQuerier) exec(ctx context.Context, query string, args ...any) (int64, error) {
	result, err := q.tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// lockProject takes SQLite's write intent on the owning project row.
//
// SQLite has no SELECT ... FOR UPDATE, and a deferred transaction would read
// the environment count as a reader and only discover it cannot write when it
// tried to insert — after the cap decision had already been made. Writing the
// project row moves the transaction to RESERVED here, which is SQLite's
// equivalent of the row lock PostgreSQL takes, and it happens before anything
// is counted.
//
// The row is set to its own value: this takes a lock, it does not change a
// project. RowsAffected doubles as the existence check, so a missing project
// costs no second query.
func lockProjectForWrite(ctx context.Context, w environmentWriter, projectID string) error {
	affected, err := w.exec(ctx, w.rebind(
		`UPDATE `+tableProjects+` SET name = name WHERE id = ?`), projectID)
	if err != nil {
		return fmt.Errorf("platform: lock project: %w", err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: project %s", ErrStoreNotFound, preview(projectID))
	}
	return nil
}

func (q sqlExecQuerier) lockProject(ctx context.Context, projectID string) error {
	return lockProjectForWrite(ctx, q, projectID)
}

// CreateEnvironment stores one environment under the cap, atomically.
//
// The whole check-then-insert sequence runs in one write transaction.
// BEGIN IMMEDIATE — expressed here as an immediate write against the project
// row — rather than a deferred transaction, so the write intent is taken
// before the count is read instead of being upgraded after it. Relying on
// SetMaxOpenConns(1) would put the guarantee in a pool setting rather than in
// the code that depends on it, and a later pool change would silently remove
// it.
//
// The checks are ordered, and the order is the contract: missing project,
// then existing identity, then the cap. A ref the project already has is
// ErrStoreAlreadyExists whatever the count, because that request adds nothing.
func (s *SQLiteStore) CreateEnvironment(ctx context.Context, env Environment) error {
	if env.Ref() == "" || env.ProjectID() == "" {
		return fmt.Errorf("%w: environment has no identity", ErrInvalidID)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: create environment: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	// Take the write lock first. SQLite has no SELECT ... FOR UPDATE, and a
	// deferred transaction would read the count as a reader and only then
	// discover it cannot write. Touching the owning project row establishes
	// the write intent at the same granularity PostgreSQL locks, and it fails
	// here rather than after the decision has been made.
	writer := sqlExecQuerier{tx}
	if err := writer.lockProject(ctx, string(env.ProjectID())); err != nil {
		return err
	}

	rank, ranked := env.Rank()
	if err := insertEnvironmentLocked(ctx, writer, env, rank, ranked); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: create environment: %w", err)
	}
	return nil
}

// Environment loads one environment by (project, ref).
func (s *SQLiteStore) Environment(
	ctx context.Context, projectID ProjectID, ref EnvironmentRef,
) (Environment, error) {
	return loadEnvironment(ctx, sqlQuerier{s.db}, projectID, ref)
}

// UpdateEnvironment replaces previous with next if the stored revision still
// matches previous's.
//
// One predicated UPDATE, so the database serializes concurrent writers with
// no lock held across a round trip: the predicate *is* the revision. A
// non-matching row means either the environment is gone or somebody else
// moved it, and the distinction is resolved by a follow-up read rather than
// guessed at.
func (s *SQLiteStore) UpdateEnvironment(ctx context.Context, previous, next Environment) error {
	if err := validateEnvironmentUpdate(previous, next); err != nil {
		return err
	}
	rank, ranked := next.Rank()
	result, err := s.db.ExecContext(ctx,
		`UPDATE `+tableEnvironments+`
		 SET name = ?, rank = ?, status = ?, revision = ?
		 WHERE project_id = ? AND ref = ? AND revision = ?`,
		next.Name(), nullRank(rank, ranked), string(next.Status()), int64(next.Revision()),
		string(previous.ProjectID()), string(previous.Ref()), int64(previous.Revision()))
	if err != nil {
		return fmt.Errorf("platform: update environment: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("platform: update environment: %w", err)
	}
	if affected == 0 {
		return environmentUpdateMiss(ctx, sqlQuerier{s.db}, previous)
	}
	return nil
}

// ProjectEnvironments returns one bounded page in ref byte order.
func (s *SQLiteStore) ProjectEnvironments(
	ctx context.Context, projectID ProjectID, after EnvironmentRef, limit int,
) ([]Environment, error) {
	if err := validateEnvironmentPage(after, limit); err != nil {
		return nil, err
	}
	if err := s.requireExists(ctx, tableProjects, "project", string(projectID)); err != nil {
		return nil, err
	}
	return queryEnvironmentPage(ctx, sqlQuerier{s.db}, projectID, after, limit)
}

// ---------------------------------------------------------------------
// Hierarchy collections (task 074)
// ---------------------------------------------------------------------

// Projects returns one bounded page of projects in id byte order.
func (s *SQLiteStore) Projects(
	ctx context.Context, after ProjectID, limit int,
) ([]Project, error) {
	if err := validateListPage("project", string(after), limit); err != nil {
		return nil, err
	}
	// No parent to verify: this is the root collection, and an empty platform
	// is an empty page rather than a missing anything.
	return queryProjectPage(ctx, sqlQuerier{s.db}, after, limit)
}

// ProjectAgents returns one bounded page of a project's agents.
//
// The parent is checked before the scan so a project that does not exist is
// ErrStoreNotFound rather than an empty page — a caller browsing a hierarchy
// needs to tell "no agents yet" from "wrong identifier", and an empty array
// answers both.
func (s *SQLiteStore) ProjectAgents(
	ctx context.Context, projectID ProjectID, after AgentID, limit int,
) ([]Agent, error) {
	if err := validateListPage("agent", string(after), limit); err != nil {
		return nil, err
	}
	if err := s.requireExists(ctx, tableProjects, "project", string(projectID)); err != nil {
		return nil, err
	}
	return queryAgentPage(ctx, sqlQuerier{s.db}, projectID, after, limit)
}

// AgentCandidates returns one bounded page of an agent's candidates.
func (s *SQLiteStore) AgentCandidates(
	ctx context.Context, agentID AgentID, after CandidateID, limit int,
) ([]Candidate, error) {
	if err := validateListPage("candidate", string(after), limit); err != nil {
		return nil, err
	}
	if err := s.requireExists(ctx, tableAgents, "agent", string(agentID)); err != nil {
		return nil, err
	}
	return queryCandidatePage(ctx, sqlQuerier{s.db}, agentID, after, limit)
}

// CandidateEvaluationRuns returns one bounded page of a candidate's runs.
func (s *SQLiteStore) CandidateEvaluationRuns(
	ctx context.Context, candidateID CandidateID, after EvaluationRunID, limit int,
) ([]EvaluationRun, error) {
	if err := validateListPage("evaluation run", string(after), limit); err != nil {
		return nil, err
	}
	if err := s.requireExists(ctx, tableCandidates, "candidate", string(candidateID)); err != nil {
		return nil, err
	}
	return queryRunPage(ctx, sqlQuerier{s.db}, candidateID, after, limit)
}

// ---------------------------------------------------------------------
// Promotions
// ---------------------------------------------------------------------

// lockEnvironment takes SQLite's write intent on one environment row.
//
// Not a row lock — SQLite has none. It is how the transaction becomes a
// writer before it reads anything, and its RowsAffected doubles as the
// existence check. The same no-op-write idiom lockProjectForWrite uses for the
// creation cap, narrowed from the project row to the two environments a
// promotion names. It changes no column, so it advances no revision.
func (q sqlExecQuerier) lockEnvironment(ctx context.Context, projectID, ref string) error {
	affected, err := q.exec(ctx,
		`UPDATE `+tableEnvironments+` SET name = name WHERE project_id = ? AND ref = ?`,
		projectID, ref)
	if err != nil {
		return fmt.Errorf("platform: lock environment: %w", err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: environment %s in project %s",
			ErrStoreNotFound, preview(ref), preview(projectID))
	}
	return nil
}

// CreatePromotion stores one decision, revalidating the environment state it
// was built against.
//
// One write transaction, entered with write intent **before** anything is
// read — the BEGIN IMMEDIATE equivalent task 065 established, never a reliance
// on SetMaxOpenConns(1). SQLite serializes writers database-wide whatever rows
// they touch, so what matters here is not lock granularity but the absence of
// a gap: the authoritative re-read, the revision comparison, the CanPromote
// re-ask and the insert are one atomic decision.
//
// Both environments are touched in (project_id, ref) byte order, matching
// PostgreSQL's sequence for readability rather than for deadlock avoidance,
// which SQLite's serialization already provides.
func (s *SQLiteStore) CreatePromotion(ctx context.Context, promotion Promotion) error {
	if promotion.ID() == "" || promotion.ProjectID() == "" {
		return fmt.Errorf("%w: promotion has no identity", ErrInvalidID)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: create promotion: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	writer := sqlExecQuerier{tx}
	for _, ref := range promotionEnvironmentOrder(promotion) {
		if err := writer.lockEnvironment(
			ctx, string(promotion.ProjectID()), string(ref)); err != nil {
			return err
		}
	}

	if err := insertPromotionLocked(ctx, writer, promotion); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: create promotion: %w", err)
	}
	return nil
}

// Promotion loads one recorded decision by identifier.
func (s *SQLiteStore) Promotion(ctx context.Context, id PromotionID) (Promotion, error) {
	if id == "" {
		return Promotion{}, fmt.Errorf("%w: promotion id is empty", ErrInvalidID)
	}
	return loadPromotion(ctx, sqlQuerier{s.db}, id)
}

// ProjectPromotions returns one bounded page in identifier byte order.
func (s *SQLiteStore) ProjectPromotions(
	ctx context.Context, projectID ProjectID, after PromotionID, limit int,
) ([]Promotion, error) {
	if err := validatePromotionPage(after, limit); err != nil {
		return nil, err
	}
	if err := s.requireExists(ctx, tableProjects, "project", string(projectID)); err != nil {
		return nil, err
	}
	return queryPromotionPage(ctx, sqlQuerier{s.db}, projectID, after, limit)
}

// ---------------------------------------------------------------------
// Evaluation runs
// ---------------------------------------------------------------------

// CreateEvaluationRun stores a run. A missing candidate is ErrStoreNotFound.
func (s *SQLiteStore) CreateEvaluationRun(ctx context.Context, run EvaluationRun) error {
	if err := validateRunBinding(run); err != nil {
		return err
	}
	if err := s.requireExists(ctx, tableCandidates, "candidate", string(run.CandidateID())); err != nil {
		return err
	}
	key, err := recencyKey(run.CreatedAt())
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO `+tableRuns+`
		 (id, candidate_id, environment, behavioral_profile, status,
		  created_at, started_at, finished_at, failure_reason, created_order)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		string(run.ID()), string(run.CandidateID()), string(run.Environment()),
		string(run.BehavioralProfile()), string(run.Status()),
		timeText(run.CreatedAt()), nullTimeText(run.StartedAt()),
		nullTimeText(run.FinishedAt()), run.FailureReason(), key)
	return s.writeError("evaluation run", string(run.ID()), err)
}

// EvaluationRun loads a run by id.
func (s *SQLiteStore) EvaluationRun(ctx context.Context, id EvaluationRunID) (EvaluationRun, error) {
	return loadRun(ctx, sqlQuerier{s.db}, id)
}

func loadRun(ctx context.Context, q rowQuerier, id EvaluationRunID) (EvaluationRun, error) {
	var candidateID, environment, profile, status, createdAt, failureReason string
	var startedAt, finishedAt sql.NullString

	err := q.queryRow(ctx, q.rebind(
		`SELECT candidate_id, environment, behavioral_profile, status,
		        created_at, started_at, finished_at, failure_reason
		 FROM `+tableRuns+` WHERE id = ?`), string(id)).
		Scan(&candidateID, &environment, &profile, &status,
			&createdAt, &startedAt, &finishedAt, &failureReason)
	if q.noRows(err) {
		return EvaluationRun{}, fmt.Errorf("%w: evaluation run %s", ErrStoreNotFound, preview(string(id)))
	}
	if err != nil {
		return EvaluationRun{}, fmt.Errorf("platform: load evaluation run: %w", err)
	}

	return rehydrateRun(id, storedRun{
		candidateID:   CandidateID(candidateID),
		environment:   EnvironmentRef(environment),
		profile:       BehavioralProfileRef(profile),
		status:        RunStatus(status),
		createdAt:     createdAt,
		startedAt:     startedAt,
		finishedAt:    finishedAt,
		failureReason: failureReason,
	})
}

type storedRun struct {
	candidateID   CandidateID
	environment   EnvironmentRef
	profile       BehavioralProfileRef
	status        RunStatus
	createdAt     string
	startedAt     sql.NullString
	finishedAt    sql.NullString
	failureReason string
}

// rehydrateRun rebuilds a run by replaying its domain transitions.
//
// Private lifecycle fields are never written directly and then marked valid.
// Replaying means a corrupted chronology, an impossible status, or a failure
// reason on a completed run fails the same invariants a live value would —
// which is why this returns ErrStoreCorrupt rather than a repaired timestamp.
func rehydrateRun(id EvaluationRunID, stored storedRun) (EvaluationRun, error) {
	corrupt := func(format string, args ...any) (EvaluationRun, error) {
		return EvaluationRun{}, fmt.Errorf("%w: evaluation run %s: "+format,
			append([]any{ErrStoreCorrupt, preview(string(id))}, args...)...)
	}

	createdAt, err := parseTimeText("created_at", stored.createdAt)
	if err != nil {
		return EvaluationRun{}, err
	}
	startedAt, err := parseNullTimeText("started_at", stored.startedAt)
	if err != nil {
		return EvaluationRun{}, err
	}
	finishedAt, err := parseNullTimeText("finished_at", stored.finishedAt)
	if err != nil {
		return EvaluationRun{}, err
	}

	run, err := NewEvaluationRun(id, stored.candidateID, stored.environment, stored.profile, createdAt)
	if err != nil {
		return corrupt("%v", err)
	}

	start := func() error {
		run, err = run.Start(startedAt)
		return err
	}

	switch stored.status {
	case RunPending:
		if !startedAt.IsZero() || !finishedAt.IsZero() || stored.failureReason != "" {
			return corrupt("pending run carries lifecycle state")
		}

	case RunRunning:
		if !finishedAt.IsZero() || stored.failureReason != "" {
			return corrupt("running run carries terminal state")
		}
		if err := start(); err != nil {
			return corrupt("%v", err)
		}

	case RunCompleted:
		if stored.failureReason != "" {
			return corrupt("completed run carries a failure reason")
		}
		if err := start(); err != nil {
			return corrupt("%v", err)
		}
		if run, err = run.Complete(finishedAt); err != nil {
			return corrupt("%v", err)
		}

	case RunFailed:
		if err := start(); err != nil {
			return corrupt("%v", err)
		}
		if run, err = run.Fail(finishedAt, stored.failureReason); err != nil {
			return corrupt("%v", err)
		}

	case RunCancelled:
		// Cancellable from pending or running, and the stored start time is
		// what distinguishes them.
		if !startedAt.IsZero() {
			if err := start(); err != nil {
				return corrupt("%v", err)
			}
		}
		if run, err = run.Cancel(finishedAt); err != nil {
			return corrupt("%v", err)
		}
		if stored.failureReason != "" {
			return corrupt("cancelled run carries a failure reason")
		}

	default:
		return corrupt("unknown status %q", preview(string(stored.status)))
	}

	// The replay must reproduce exactly what was stored. If it does not, the
	// row and the domain disagree about what this run is.
	if run.Status() != stored.status {
		return corrupt("replayed status %q does not match stored %q",
			run.Status(), preview(string(stored.status)))
	}
	if !run.StartedAt().Equal(startedAt) || !run.FinishedAt().Equal(finishedAt) {
		return corrupt("replayed lifecycle times do not match stored values")
	}
	return run, nil
}

// UpdateEvaluationRun replaces previous with next under compare-and-swap.
func (s *SQLiteStore) UpdateEvaluationRun(ctx context.Context, previous, next EvaluationRun) error {
	if err := validateRunBinding(previous); err != nil {
		return fmt.Errorf("previous run: %w", err)
	}
	if err := validateRunBinding(next); err != nil {
		return fmt.Errorf("next run: %w", err)
	}
	if previous.ID() != next.ID() {
		return fmt.Errorf("%w: run identity changed from %s to %s",
			ErrStoreConflict, preview(string(previous.ID())), preview(string(next.ID())))
	}
	// Identity a transition may never alter. Checked here rather than trusted
	// because an update is the only place a caller could smuggle one through.
	if previous.CandidateID() != next.CandidateID() ||
		previous.Environment() != next.Environment() ||
		previous.BehavioralProfile() != next.BehavioralProfile() ||
		!previous.CreatedAt().Equal(next.CreatedAt()) {
		return fmt.Errorf("%w: run %s changed immutable identity",
			ErrStoreConflict, preview(string(previous.ID())))
	}
	if err := validTransition(previous, next); err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: update evaluation run: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	stored, err := loadRun(ctx, sqlQuerier{tx}, previous.ID())
	if err != nil {
		return err
	}
	if !sameRun(stored, previous) {
		return fmt.Errorf("%w: evaluation run %s is now %s, not %s",
			ErrStoreConflict, preview(string(previous.ID())), stored.Status(), previous.Status())
	}

	// The expected previous status is part of the statement, not only of the
	// Go check above.
	//
	// The check alone is sound here because this store holds one connection, so
	// the read and the write cannot interleave with another writer. That is a
	// property of the SQLite configuration rather than of this operation, and a
	// backend with a connection pool does not have it: two callers would both
	// read `created`, both pass, and both write — the second silently losing
	// the first. Putting the predicate in SQL makes the compare-and-swap the
	// doc comment promises true of the operation itself, on every backend.
	result, err := tx.ExecContext(ctx,
		`UPDATE `+tableRuns+`
		 SET status = ?, started_at = ?, finished_at = ?, failure_reason = ?
		 WHERE id = ? AND status = ?`,
		string(next.Status()), nullTimeText(next.StartedAt()),
		nullTimeText(next.FinishedAt()), next.FailureReason(),
		string(next.ID()), string(previous.Status()))
	if err != nil {
		return fmt.Errorf("platform: update evaluation run: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("platform: update evaluation run: %w", err)
	}
	if affected != 1 {
		// The row moved between the read above and this write. Same meaning as
		// the staleness check, reported the same way.
		return fmt.Errorf("%w: evaluation run %s is no longer %s",
			ErrStoreConflict, preview(string(previous.ID())), previous.Status())
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: update evaluation run: %w", err)
	}
	return nil
}

// validTransition proves next is reachable from previous by asking the domain
// rather than re-implementing its state machine here.
func validTransition(previous, next EvaluationRun) error {
	conflict := func() error {
		return fmt.Errorf("%w: %s cannot become %s",
			ErrStoreConflict, previous.Status(), next.Status())
	}

	var produced EvaluationRun
	var err error
	switch next.Status() {
	case RunRunning:
		produced, err = previous.Start(next.StartedAt())
	case RunCompleted:
		produced, err = previous.Complete(next.FinishedAt())
	case RunFailed:
		produced, err = previous.Fail(next.FinishedAt(), next.FailureReason())
	case RunCancelled:
		produced, err = previous.Cancel(next.FinishedAt())
	case RunPending:
		// Nothing transitions back to pending.
		return conflict()
	default:
		return fmt.Errorf("%w: unknown target status %q", ErrStoreConflict, preview(string(next.Status())))
	}
	if err != nil {
		return fmt.Errorf("%w: %s cannot become %s: %w",
			ErrStoreConflict, previous.Status(), next.Status(), err)
	}
	if !sameRun(produced, next) {
		return conflict()
	}
	return nil
}

// sameRun compares every persisted field, which is what makes the
// compare-and-swap meaningful.
func sameRun(a, b EvaluationRun) bool {
	return a.ID() == b.ID() &&
		a.CandidateID() == b.CandidateID() &&
		a.Environment() == b.Environment() &&
		a.BehavioralProfile() == b.BehavioralProfile() &&
		a.Status() == b.Status() &&
		a.CreatedAt().Equal(b.CreatedAt()) &&
		a.StartedAt().Equal(b.StartedAt()) &&
		a.FinishedAt().Equal(b.FinishedAt()) &&
		a.FailureReason() == b.FailureReason()
}

// ---------------------------------------------------------------------
// Evaluation evidence
// ---------------------------------------------------------------------

// SaveEvaluationEvidence replaces one run's latest evidence, atomically.
func (s *SQLiteStore) SaveEvaluationEvidence(
	ctx context.Context,
	aggregate EvaluationAggregate,
	snapshot BehaviorSnapshot,
) error {
	if err := validateEvidencePair(aggregate, snapshot); err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: save evaluation evidence: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	// The run must exist and agree — evidence is never stored under a run
	// merely because a RunID string matched.
	run, err := loadRun(ctx, sqlQuerier{tx}, aggregate.RunID())
	if err != nil {
		return err
	}
	if run.CandidateID() != aggregate.CandidateID() ||
		run.Environment() != aggregate.Environment() ||
		run.BehavioralProfile() != aggregate.BehavioralProfile() {
		return fmt.Errorf("%w: evidence identity does not match stored run %s",
			ErrStoreConflict, preview(string(aggregate.RunID())))
	}

	if err := checkEvidenceNotStale(ctx, sqlQuerier{tx}, aggregate, snapshot); err != nil {
		return err
	}

	if err := s.writeEvidence(ctx, tx, aggregate, snapshot); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: save evaluation evidence: %w", err)
	}
	return nil
}

// validateEvidencePair checks the two halves describe one run and one moment.
func validateEvidencePair(aggregate EvaluationAggregate, snapshot BehaviorSnapshot) error {
	if !aggregate.bound {
		return fmt.Errorf("%w: aggregate did not come from NewEvaluationAggregate", ErrUnboundAggregate)
	}
	if !snapshot.bound {
		return fmt.Errorf("%w: snapshot did not come from a BehaviorCollector", ErrUnboundCollector)
	}

	if aggregate.RunID() != snapshot.RunID() ||
		aggregate.CandidateID() != snapshot.CandidateID() ||
		aggregate.Environment() != snapshot.Environment() ||
		aggregate.BehavioralProfile() != snapshot.BehavioralProfile() {
		return fmt.Errorf("%w: aggregate and snapshot describe different evaluations",
			ErrStoreConflict)
	}

	switch {
	case snapshot.Complete():
		// Both consumed the same stream, so the counts must agree.
		if aggregate.RecordCount() != snapshot.ObservationCount() {
			return fmt.Errorf(
				"%w: complete snapshot observed %d records, aggregate observed %d",
				ErrStoreConflict, snapshot.ObservationCount(), aggregate.RecordCount())
		}
	default:
		// Task 054 allows a saturated snapshot for diagnostics, and depending
		// on how the caller handled the capacity error it may hold fewer
		// observations than the aggregate. Equality is wrong here; going
		// *over* the aggregate still is not.
		if snapshot.ObservationCount() > aggregate.RecordCount() {
			return fmt.Errorf(
				"%w: incomplete snapshot observed %d records, more than the aggregate's %d",
				ErrStoreConflict, snapshot.ObservationCount(), aggregate.RecordCount())
		}
	}
	return nil
}

// checkEvidenceNotStale refuses writes that would move evidence backwards.
func checkEvidenceNotStale(
	ctx context.Context, q evidenceQuerier,
	aggregate EvaluationAggregate, snapshot BehaviorSnapshot,
) error {
	present, err := evidenceRowsPresent(ctx, q, aggregate.RunID())
	if err != nil {
		return err
	}
	switch {
	case present.neither():
		return nil // genuinely the first evidence for this run
	case !present.both():
		// Half a pair. Writing over it would complete the record and destroy
		// the only sign that something went wrong, so it is refused and left
		// exactly as found for an explicit recovery decision.
		return partialEvidenceError(aggregate.RunID(), present)
	}

	storedAggregate, storedSnapshot, err := loadEvidence(ctx, q, aggregate.RunID())
	if err != nil {
		return err
	}

	// Saturation is sticky: once durable evidence records that the collector
	// overflowed, a later write cannot restore the run to complete. That is a
	// fact about what was observed, not a state to be corrected.
	if !storedSnapshot.Complete() && snapshot.Complete() {
		return fmt.Errorf("%w: run %s already recorded an incomplete snapshot",
			ErrStoreConflict, preview(string(aggregate.RunID())))
	}

	switch {
	case aggregate.RecordCount() < storedAggregate.RecordCount():
		return fmt.Errorf("%w: incoming evidence observed %d records, stored evidence %d",
			ErrStoreConflict, aggregate.RecordCount(), storedAggregate.RecordCount())

	case aggregate.RecordCount() == storedAggregate.RecordCount():
		// Identical is an idempotent retry; divergent is two different views
		// of the same moment, and picking one silently would be a guess.
		if !sameAggregate(storedAggregate, aggregate) || !sameSnapshot(storedSnapshot, snapshot) {
			return fmt.Errorf("%w: different evidence already stored at %d records",
				ErrStoreConflict, aggregate.RecordCount())
		}
	}
	return nil
}

func (s *SQLiteStore) writeEvidence(
	ctx context.Context, tx *sql.Tx,
	a EvaluationAggregate, snapshot BehaviorSnapshot,
) error {
	// Columns and args both come from the shared list, so this backend and
	// PostgreSQL cannot disagree about the aggregate's forty-four columns.
	columns := aggregateInsertColumns()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO `+tableAggregates+` (`+strings.Join(columns, ", ")+`)
		 VALUES (`+placeholders(len(columns))+`)
		 ON CONFLICT(run_id) DO UPDATE SET `+onConflictAssignments(columns[1:]),
		aggregateInsertArgs(a)...); err != nil {
		return fmt.Errorf("platform: write aggregate: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO `+tableSnapshots+`
		 (run_id, candidate_id, environment, behavioral_profile,
		  observation_count, distinct_count, complete)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(run_id) DO UPDATE SET
			observation_count = excluded.observation_count,
			distinct_count = excluded.distinct_count,
			complete = excluded.complete`,
		string(snapshot.RunID()), string(snapshot.CandidateID()),
		string(snapshot.Environment()), string(snapshot.BehavioralProfile()),
		uint64Text(snapshot.ObservationCount()), snapshot.DistinctBehaviorCount(),
		boolInt(snapshot.Complete())); err != nil {
		return fmt.Errorf("platform: store snapshot: %w", err)
	}

	// Replace the bounded entry set wholesale. This is the one cascade in the
	// schema, and it is private to an atomic evidence replacement rather than
	// product-visible deletion.
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM `+tableEntries+` WHERE run_id = ?`, string(snapshot.RunID())); err != nil {
		return fmt.Errorf("platform: replace behavior entries: %w", err)
	}

	for _, entry := range snapshot.Entries() {
		if _, err := tx.ExecContext(ctx, sqliteBehaviorEntryInsert,
			behaviorEntryInsertArgs(snapshot.RunID(), entry)...); err != nil {
			return fmt.Errorf("platform: store behavior entry: %w", err)
		}
	}
	return nil
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// withReadTx runs a multi-query read inside one transaction.
//
// Loading evidence issues several queries — aggregate, snapshot header,
// entries, and the owning run. Outside a transaction each is its own implicit
// one, so a concurrent ingest committing between them tears the read: a
// snapshot from after the write beside an aggregate from before it, which the
// consistency checks then correctly report as corruption.
//
// The store holds a single connection, so this also serializes against
// writers. That is a real cost and the right one: the alternative is reads
// that occasionally invent an inconsistency that never existed durably.
func (s *SQLiteStore) withReadTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("platform: begin read: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // a read transaction is always rolled back
	return fn(tx)
}

// EvaluationEvidence loads one run's latest aggregate and snapshot.
func (s *SQLiteStore) EvaluationEvidence(
	ctx context.Context, id EvaluationRunID,
) (EvaluationAggregate, BehaviorSnapshot, error) {
	var aggregate EvaluationAggregate
	var snapshot BehaviorSnapshot
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		aggregate, snapshot, err = loadEvidence(ctx, sqlQuerier{tx}, id)
		return err
	})
	if err != nil {
		return EvaluationAggregate{}, BehaviorSnapshot{}, err
	}
	return aggregate, snapshot, nil
}

// evidencePresence is which halves of a run's evidence exist, established
// without reading or trusting their content.
//
// It exists because "no aggregate row" is not proof that a run has no
// evidence. Exactly one half present is a partial write or a partial restore,
// and treating it as first-write state would let the next save quietly
// complete the pair and erase every trace that anything went wrong.
type evidencePresence struct {
	aggregate bool
	snapshot  bool
}

func (p evidencePresence) both() bool    { return p.aggregate && p.snapshot }
func (p evidencePresence) neither() bool { return !p.aggregate && !p.snapshot }

func evidenceRowsPresent(ctx context.Context, q rowQuerier, id EvaluationRunID) (evidencePresence, error) {
	exists := func(table string) (bool, error) {
		var one int
		err := q.queryRow(ctx,
			q.rebind(`SELECT 1 FROM `+table+` WHERE run_id = ?`), string(id)).Scan(&one)
		switch {
		case q.noRows(err):
			return false, nil
		case err != nil:
			return false, fmt.Errorf("platform: inspect evidence: %w", err)
		}
		return true, nil
	}

	aggregate, err := exists(tableAggregates)
	if err != nil {
		return evidencePresence{}, err
	}
	snapshot, err := exists(tableSnapshots)
	if err != nil {
		return evidencePresence{}, err
	}
	return evidencePresence{aggregate: aggregate, snapshot: snapshot}, nil
}

// partialEvidenceError describes a half-present pair. Corruption, never
// "not found": the run demonstrably has evidence, and it cannot be trusted.
func partialEvidenceError(id EvaluationRunID, p evidencePresence) error {
	held, missing := "an aggregate", "snapshot"
	if p.snapshot {
		held, missing = "a snapshot", "aggregate"
	}
	return fmt.Errorf("%w: run %s holds %s with no %s",
		ErrStoreCorrupt, preview(string(id)), held, missing)
}

// loadEvidence returns trusted values only when all seven conditions hold:
// both rows exist; the aggregate validates on its own; the snapshot and its
// entries validate on their own; the two agree with each other; and both
// agree with the persisted EvaluationRun. Otherwise nothing bound escapes.
func loadEvidence(
	ctx context.Context, q evidenceQuerier, id EvaluationRunID,
) (EvaluationAggregate, BehaviorSnapshot, error) {
	present, err := evidenceRowsPresent(ctx, q, id)
	if err != nil {
		return EvaluationAggregate{}, BehaviorSnapshot{}, err
	}
	switch {
	case present.neither():
		return EvaluationAggregate{}, BehaviorSnapshot{}, fmt.Errorf(
			"%w: evidence for run %s", ErrStoreNotFound, preview(string(id)))
	case !present.both():
		return EvaluationAggregate{}, BehaviorSnapshot{}, partialEvidenceError(id, present)
	}

	aggregate, err := loadAggregate(ctx, q, id)
	if err != nil {
		return EvaluationAggregate{}, BehaviorSnapshot{}, err
	}
	snapshot, err := loadSnapshot(ctx, q, id)
	if err != nil {
		return EvaluationAggregate{}, BehaviorSnapshot{}, err
	}

	// The pair must still agree after restoration. A stored aggregate and a
	// stored snapshot that disagree were never written together by this code.
	if err := validateEvidencePair(aggregate, snapshot); err != nil {
		return EvaluationAggregate{}, BehaviorSnapshot{}, fmt.Errorf(
			"%w: stored evidence for run %s is inconsistent: %w",
			ErrStoreCorrupt, preview(string(id)), err)
	}

	// And with the run itself. Two halves agreeing with each other proves
	// only that they were edited consistently — the authoritative statement
	// of what this run is lives in the runs table, and evidence that
	// contradicts it describes some other evaluation.
	run, err := loadRun(ctx, q, id)
	if err != nil {
		if errors.Is(err, ErrStoreNotFound) {
			return EvaluationAggregate{}, BehaviorSnapshot{}, fmt.Errorf(
				"%w: run %s holds evidence but the run itself is missing",
				ErrStoreCorrupt, preview(string(id)))
		}
		return EvaluationAggregate{}, BehaviorSnapshot{}, err
	}
	if err := validateRestoredEvidenceAgainstRun(run, aggregate, snapshot); err != nil {
		return EvaluationAggregate{}, BehaviorSnapshot{}, err
	}
	return aggregate, snapshot, nil
}

// validateRestoredEvidenceAgainstRun binds restored evidence back to the run
// it claims to describe.
//
// Read-path corruption, not a write conflict: ErrStoreConflict describes a
// valid caller operation racing current durable state, and nothing here was
// produced by a caller operation at all.
func validateRestoredEvidenceAgainstRun(
	run EvaluationRun, aggregate EvaluationAggregate, snapshot BehaviorSnapshot,
) error {
	for _, f := range []struct {
		name                          string
		runValue, aggValue, snapValue string
	}{
		{"run id", string(run.ID()), string(aggregate.RunID()), string(snapshot.RunID())},
		{"candidate id", string(run.CandidateID()), string(aggregate.CandidateID()), string(snapshot.CandidateID())},
		{"environment", string(run.Environment()), string(aggregate.Environment()), string(snapshot.Environment())},
		{"behavioral profile", string(run.BehavioralProfile()),
			string(aggregate.BehavioralProfile()), string(snapshot.BehavioralProfile())},
	} {
		if f.aggValue != f.runValue || f.snapValue != f.runValue {
			return fmt.Errorf(
				"%w: run %s records %s %s, but its stored evidence says %s/%s",
				ErrStoreCorrupt, preview(string(run.ID())), f.name,
				preview(f.runValue), preview(f.aggValue), preview(f.snapValue))
		}
	}
	return nil
}

// sameAggregate compares every persisted field.
func sameAggregate(a, b EvaluationAggregate) bool {
	return a.RunID() == b.RunID() &&
		a.CandidateID() == b.CandidateID() &&
		a.Environment() == b.Environment() &&
		a.BehavioralProfile() == b.BehavioralProfile() &&
		a.RecordCount() == b.RecordCount() &&
		a.FirstObservedAt().Equal(b.FirstObservedAt()) &&
		a.LastObservedAt().Equal(b.LastObservedAt()) &&
		a.Decisions() == b.Decisions() &&
		a.Risks() == b.Risks() &&
		a.Approvals() == b.Approvals() &&
		a.PolicySelection() == b.PolicySelection() &&
		a.IdentityConfidence() == b.IdentityConfidence() &&
		a.AnomalyScore() == b.AnomalyScore() &&
		a.AnomalyConfidence() == b.AnomalyConfidence() &&
		a.TrustScore() == b.TrustScore() &&
		a.ContextRisk() == b.ContextRisk()
}

// sameSnapshot compares identity, counts, completeness and every entry.
func sameSnapshot(a, b BehaviorSnapshot) bool {
	if a.RunID() != b.RunID() ||
		a.CandidateID() != b.CandidateID() ||
		a.Environment() != b.Environment() ||
		a.BehavioralProfile() != b.BehavioralProfile() ||
		a.ObservationCount() != b.ObservationCount() ||
		a.Complete() != b.Complete() {
		return false
	}
	return slices.Equal(a.entries, b.entries)
}

// ---------------------------------------------------------------------
// Restoration, with validation before the bound marker
// ---------------------------------------------------------------------

// loadAggregate restores an aggregate, validating before setting bound.
//
// The marker is what tasks 053-056 trust. Setting it on unvalidated storage
// would make every downstream guarantee conditional on the database being
// undamaged, so every invariant a live aggregate satisfies is re-proved here.
func loadAggregate(ctx context.Context, q rowQuerier, id EvaluationRunID) (EvaluationAggregate, error) {
	var candidateID, environment, profile, recordCount string
	var firstObserved, lastObserved sql.NullString
	counts := make([]string, 17)
	metricCounts := make([]string, 5)
	metricValues := make([]float64, 15)
	// Schema 6, task 084: five duration counters then four status counters, in
	// aggregateOperationalColumns order.
	operational := make([]string, len(aggregateOperationalColumns()))

	dest := []any{
		&candidateID, &environment, &profile, &recordCount, &firstObserved, &lastObserved,
	}
	for i := range counts {
		dest = append(dest, &counts[i])
	}
	for i := range 5 {
		dest = append(dest, &metricCounts[i],
			&metricValues[i*3], &metricValues[i*3+1], &metricValues[i*3+2])
	}
	for i := range operational {
		dest = append(dest, &operational[i])
	}

	err := q.queryRow(ctx,
		q.rebind(`SELECT candidate_id, environment, behavioral_profile,
		        record_count, first_observed_at, last_observed_at,
		        decision_allow, decision_observe_only, decision_alert,
		        decision_challenge, decision_require_approval, decision_block,
		        risk_low, risk_medium, risk_high, risk_critical,
		        approval_unspecified, approval_not_required, approval_required,
		        approval_approved, approval_denied,
		        policy_matched_rule, policy_matched_default,
		        identity_confidence_count, identity_confidence_sum, identity_confidence_min, identity_confidence_max,
		        anomaly_score_count, anomaly_score_sum, anomaly_score_min, anomaly_score_max,
		        anomaly_confidence_count, anomaly_confidence_sum, anomaly_confidence_min, anomaly_confidence_max,
		        trust_score_count, trust_score_sum, trust_score_min, trust_score_max,
		        context_risk_count, context_risk_sum, context_risk_min, context_risk_max,
		        duration_count, duration_unobserved, duration_sum, duration_min, duration_max,
		        span_status_unavailable, span_status_unset, span_status_ok, span_status_error
		 FROM `+tableAggregates+` WHERE run_id = ?`), string(id)).Scan(dest...)
	if q.noRows(err) {
		return EvaluationAggregate{}, fmt.Errorf("%w: evidence for run %s", ErrStoreNotFound, preview(string(id)))
	}
	if err != nil {
		return EvaluationAggregate{}, fmt.Errorf("platform: load aggregate: %w", err)
	}

	parsed := make([]uint64, len(counts))
	for i, raw := range counts {
		if parsed[i], err = parseUint64Text("aggregate count", raw); err != nil {
			return EvaluationAggregate{}, err
		}
	}
	records, err := parseUint64Text("record_count", recordCount)
	if err != nil {
		return EvaluationAggregate{}, err
	}

	firstObservedAt, err := parseNullTimeText("first_observed_at", firstObserved)
	if err != nil {
		return EvaluationAggregate{}, err
	}
	lastObservedAt, err := parseNullTimeText("last_observed_at", lastObserved)
	if err != nil {
		return EvaluationAggregate{}, err
	}

	op := make([]uint64, len(operational))
	for i, raw := range operational {
		if op[i], err = parseUint64Text("operational count", raw); err != nil {
			return EvaluationAggregate{}, err
		}
	}

	metrics := make([]MetricSummary, 5)
	for i := range metrics {
		count, err := parseUint64Text("metric count", metricCounts[i])
		if err != nil {
			return EvaluationAggregate{}, err
		}
		metrics[i] = MetricSummary{
			Count: count,
			Sum:   metricValues[i*3],
			Min:   metricValues[i*3+1],
			Max:   metricValues[i*3+2],
		}
	}

	aggregate := EvaluationAggregate{
		runID:       id,
		candidateID: CandidateID(candidateID),
		environment: EnvironmentRef(environment),
		profile:     BehavioralProfileRef(profile),

		recordCount:     records,
		firstObservedAt: firstObservedAt,
		lastObservedAt:  lastObservedAt,

		decisions: DecisionCounts{
			Allow: parsed[0], ObserveOnly: parsed[1], Alert: parsed[2],
			Challenge: parsed[3], RequireApproval: parsed[4], Block: parsed[5],
		},
		risks: RiskCounts{
			Low: parsed[6], Medium: parsed[7], High: parsed[8], Critical: parsed[9],
		},
		approvals: ApprovalCounts{
			Unspecified: parsed[10], NotRequired: parsed[11], Required: parsed[12],
			Approved: parsed[13], Denied: parsed[14],
		},
		policy: PolicySelection{MatchedRule: parsed[15], MatchedDefault: parsed[16]},

		identityConfidence: metrics[0],
		anomalyScore:       metrics[1],
		anomalyConfidence:  metrics[2],
		trustScore:         metrics[3],
		contextRisk:        metrics[4],

		// Schema 6, task 084.
		durations: DurationSummary{
			Count: op[0], Unobserved: op[1], Sum: op[2], Min: op[3], Max: op[4],
		},
		statuses: SpanStatusCounts{
			Unavailable: op[5], Unset: op[6], OK: op[7], Error: op[8],
		},
	}

	if err := validateRestoredAggregate(aggregate); err != nil {
		return EvaluationAggregate{}, fmt.Errorf("%w: aggregate for run %s: %w",
			ErrStoreCorrupt, preview(string(id)), err)
	}

	aggregate.bound = true
	return aggregate, nil
}

// validateRestoredAggregate re-proves every invariant a live aggregate holds.
func validateRestoredAggregate(a EvaluationAggregate) error {
	for _, f := range []struct{ field, value string }{
		{"run id", string(a.runID)},
		{"candidate id", string(a.candidateID)},
		{"environment", string(a.environment)},
		{"behavioral profile", string(a.profile)},
	} {
		if err := validateID(f.field, f.value); err != nil {
			return err
		}
	}

	// Overflow-safe: each Total() could wrap, so compare against the record
	// count only after confirming the parts cannot exceed it.
	for _, g := range []struct {
		name  string
		parts []uint64
	}{
		{"decision", []uint64{a.decisions.Allow, a.decisions.ObserveOnly, a.decisions.Alert,
			a.decisions.Challenge, a.decisions.RequireApproval, a.decisions.Block}},
		{"risk", []uint64{a.risks.Low, a.risks.Medium, a.risks.High, a.risks.Critical}},
		{"approval", []uint64{a.approvals.Unspecified, a.approvals.NotRequired,
			a.approvals.Required, a.approvals.Approved, a.approvals.Denied}},
		{"policy selection", []uint64{a.policy.MatchedRule, a.policy.MatchedDefault}},
	} {
		total, err := sumNoOverflow(g.parts)
		if err != nil {
			return fmt.Errorf("%s counts overflow", g.name)
		}
		if total != a.recordCount {
			return fmt.Errorf("%s counts total %d, record count is %d", g.name, total, a.recordCount)
		}
	}

	for _, m := range []struct {
		name    string
		summary MetricSummary
	}{
		{"identity confidence", a.identityConfidence},
		{"anomaly score", a.anomalyScore},
		{"anomaly confidence", a.anomalyConfidence},
		{"trust score", a.trustScore},
		{"context risk", a.contextRisk},
	} {
		if err := validateRestoredMetric(m.name, m.summary, a.recordCount); err != nil {
			return err
		}
	}

	// Task 084's operational summaries, validated on the same shared path as
	// everything above so both backends get the check.
	if err := validateRestoredOperational(a.durations, a.statuses, a.recordCount); err != nil {
		return err
	}

	if a.recordCount == 0 {
		if !a.firstObservedAt.IsZero() || !a.lastObservedAt.IsZero() {
			return errors.New("empty aggregate carries observation timestamps")
		}
		return nil
	}
	if a.firstObservedAt.IsZero() || a.lastObservedAt.IsZero() {
		return errors.New("non-empty aggregate is missing observation timestamps")
	}
	if a.lastObservedAt.Before(a.firstObservedAt) {
		return errors.New("last observation precedes the first")
	}
	return nil
}

func validateRestoredMetric(name string, m MetricSummary, records uint64) error {
	if m.Count != records {
		return fmt.Errorf("%s count %d does not match record count %d", name, m.Count, records)
	}
	// NaN and Inf are never accepted from storage: they propagate silently
	// through anything that computes with them.
	for _, v := range []struct {
		field string
		value float64
	}{{"sum", m.Sum}, {"min", m.Min}, {"max", m.Max}} {
		if math.IsNaN(v.value) || math.IsInf(v.value, 0) {
			return fmt.Errorf("%s %s is not finite", name, v.field)
		}
	}
	if m.Count == 0 {
		if m.Sum != 0 || m.Min != 0 || m.Max != 0 {
			return fmt.Errorf("%s has no observations but non-zero statistics", name)
		}
		return nil
	}
	// Every aggregated signal is a unit-interval value; task 053 validates
	// that on the way in, so storage must not widen it on the way out.
	if m.Min < 0 || m.Min > 1 || m.Max < 0 || m.Max > 1 {
		return fmt.Errorf("%s extremes outside [0,1]", name)
	}
	if m.Min > m.Max {
		return fmt.Errorf("%s minimum exceeds its maximum", name)
	}
	if m.Sum < 0 {
		return fmt.Errorf("%s sum is negative", name)
	}
	return nil
}

func sumNoOverflow(parts []uint64) (uint64, error) {
	var total uint64
	for _, p := range parts {
		if total > math.MaxUint64-p {
			return 0, errors.New("overflow")
		}
		total += p
	}
	return total, nil
}

// loadSnapshot restores a snapshot, validating before setting bound.
func loadSnapshot(ctx context.Context, q evidenceQuerier, id EvaluationRunID) (BehaviorSnapshot, error) {
	var candidateID, environment, profile, observationCount string
	var distinctCount, complete int

	err := q.queryRow(ctx, q.rebind(
		`SELECT candidate_id, environment, behavioral_profile,
		        observation_count, distinct_count, complete
		 FROM `+tableSnapshots+` WHERE run_id = ?`), string(id)).
		Scan(&candidateID, &environment, &profile, &observationCount, &distinctCount, &complete)
	if q.noRows(err) {
		return BehaviorSnapshot{}, fmt.Errorf("%w: snapshot for run %s", ErrStoreNotFound, preview(string(id)))
	}
	if err != nil {
		return BehaviorSnapshot{}, fmt.Errorf("platform: load snapshot: %w", err)
	}

	observations, err := parseUint64Text("observation_count", observationCount)
	if err != nil {
		return BehaviorSnapshot{}, err
	}

	entries, err := loadBehaviorEntries(ctx, q, id)
	if err != nil {
		return BehaviorSnapshot{}, err
	}

	completeFlag, err := parseStoredBool("snapshot complete", complete)
	if err != nil {
		return BehaviorSnapshot{}, err
	}

	snapshot := BehaviorSnapshot{
		runID:        id,
		candidateID:  CandidateID(candidateID),
		environment:  EnvironmentRef(environment),
		profile:      BehavioralProfileRef(profile),
		observations: observations,
		entries:      entries,
		complete:     completeFlag,
	}

	if err := validateRestoredSnapshot(snapshot, distinctCount); err != nil {
		return BehaviorSnapshot{}, fmt.Errorf("%w: snapshot for run %s: %w",
			ErrStoreCorrupt, preview(string(id)), err)
	}

	snapshot.bound = true
	return snapshot, nil
}

// loadBehaviorEntries reads a run's entries in ascending FingerprintID order,
// matching what Entries() guarantees for a live snapshot.
func loadBehaviorEntries(ctx context.Context, q evidenceQuerier, id EvaluationRunID) ([]BehaviorEntry, error) {
	rows, err := q.query(ctx, q.rebind(
		`SELECT fingerprint_id, actor_type, operation_category, operation_name,
		        target_name, target_category, environment, observations, `+
			columnOperationalCounts+`, `+columnFidelityCounts+`
		 FROM `+tableEntries+` WHERE run_id = ? ORDER BY fingerprint_id ASC`), string(id))
	if err != nil {
		return nil, fmt.Errorf("platform: load behavior entries: %w", err)
	}
	defer rows.Close()

	var entries []BehaviorEntry
	// The scan targets live outside the loop. Scan takes their addresses, so
	// declared inside it each would escape to the heap once per row — every
	// ingest reads a run's entries back several times, and task 081's column
	// would otherwise have added one more allocation per row to that.
	var (
		entry                                                      BehaviorEntry
		actorType, operationCategory, targetCategory, observations string
		operational, fidelity                                      string
	)
	for rows.Next() {
		entry = BehaviorEntry{}
		if err := rows.Scan(&entry.FingerprintID, &actorType, &operationCategory,
			&entry.Behavior.OperationName, &entry.Behavior.TargetName,
			&targetCategory, &entry.Behavior.Environment, &observations, &operational, &fidelity); err != nil {
			return nil, fmt.Errorf("platform: load behavior entries: %w", err)
		}

		entry.Behavior.ActorType = event.ActorType(actorType)
		entry.Behavior.OperationCategory = event.OperationCategory(operationCategory)
		entry.Behavior.TargetCategory = event.TargetCategory(targetCategory)

		if entry.Observations, err = parseUint64Text("entry observations", observations); err != nil {
			return nil, err
		}
		if entry.Operational, err = decodeOperationalCounts(operational); err != nil {
			return nil, err
		}
		if entry.Fidelity, err = decodeFidelityCounts(fidelity); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("platform: load behavior entries: %w", err)
	}
	return entries, nil
}

// validateRestoredSnapshot re-proves every invariant a live snapshot holds.
func validateRestoredSnapshot(s BehaviorSnapshot, storedDistinctCount int) error {
	for _, f := range []struct{ field, value string }{
		{"run id", string(s.runID)},
		{"candidate id", string(s.candidateID)},
		{"environment", string(s.environment)},
		{"behavioral profile", string(s.profile)},
	} {
		if err := validateID(f.field, f.value); err != nil {
			return err
		}
	}

	if len(s.entries) > maxBehaviorEntries {
		return fmt.Errorf("holds %d entries, more than the %d bound",
			len(s.entries), maxBehaviorEntries)
	}
	if len(s.entries) != storedDistinctCount {
		return fmt.Errorf("header records %d distinct behaviors, %d entries stored",
			storedDistinctCount, len(s.entries))
	}

	seenFingerprints := make(map[string]struct{}, len(s.entries))
	seenBehaviors := make(map[trustvian.StableFeatures]string, len(s.entries))
	var observed uint64

	for i, entry := range s.entries {
		if err := validateBehaviorIdentity(entry.FingerprintID, entry.Behavior, ""); err != nil {
			return err
		}
		if entry.Observations == 0 {
			return fmt.Errorf("entry %s has no observations", preview(entry.FingerprintID))
		}
		// Task 087's invariants, the same ones observe keeps on write.
		if err := validateOperationalSummary(entry.Operational, entry.Observations); err != nil {
			return fmt.Errorf("entry %s operational evidence: %w", preview(entry.FingerprintID), err)
		}
		// Task 081's invariants, the same ones the fold keeps on write.
		if err := validateBehaviorFidelity(entry.Fidelity, entry.Observations); err != nil {
			return fmt.Errorf("entry %s fidelity evidence: %w", preview(entry.FingerprintID), err)
		}
		// An entry describing a different environment than the snapshot it
		// belongs to is evidence from two runs stitched together.
		if entry.Behavior.Environment != string(s.environment) {
			return fmt.Errorf("entry %s is from environment %q, snapshot is %q",
				preview(entry.FingerprintID), preview(entry.Behavior.Environment),
				preview(string(s.environment)))
		}
		if i > 0 && s.entries[i-1].FingerprintID >= entry.FingerprintID {
			return errors.New("entries are not sorted by fingerprint id")
		}
		if _, dup := seenFingerprints[entry.FingerprintID]; dup {
			return fmt.Errorf("duplicate fingerprint %s", preview(entry.FingerprintID))
		}
		seenFingerprints[entry.FingerprintID] = struct{}{}

		// Task 054's identity relation runs both ways: one behavior cannot
		// appear under two fingerprints, or a diff would report it as both
		// added and removed.
		if other, dup := seenBehaviors[entry.Behavior]; dup {
			return fmt.Errorf("fingerprints %s and %s describe the same behavior",
				preview(other), preview(entry.FingerprintID))
		}
		seenBehaviors[entry.Behavior] = entry.FingerprintID

		if observed > math.MaxUint64-entry.Observations {
			return errors.New("entry observation counts overflow")
		}
		observed += entry.Observations
	}

	// Exact equality, for complete and incomplete snapshots alike.
	//
	// This is a property of the collector, not of completeness. Observations
	// are counted only after every check has passed, and the saturation path
	// returns before that point — so a refused record increments nothing, and
	// once saturated the collector refuses immediately. Every live snapshot
	// therefore satisfies sum(entries) == ObservationCount exactly.
	//
	// Completeness shows up one layer up instead, between the snapshot and
	// the aggregate: the aggregate may have consumed a record the collector
	// refused, which is why validateEvidencePair allows the snapshot to have
	// observed fewer records than the aggregate. Allowing the same slack
	// *inside* the snapshot would accept arithmetic no collector can produce.
	if observed != s.observations {
		return fmt.Errorf("entries account for %d observations, header records %d",
			observed, s.observations)
	}
	return nil
}

// ---------------------------------------------------------------------
// Evaluation ingest cursor
// ---------------------------------------------------------------------

var _ EvaluationIngestStore = (*SQLiteStore)(nil)

// EvaluationIngestState returns a run's ingest cursor.
//
// Three durable shapes reach here, and they mean different things:
//
//	cursor row present      → the recorded sequence and digest
//	no cursor, no evidence  → a fresh run; next sequence is 1
//	no cursor, has evidence → a task 057 database; next sequence is
//	                          RecordCount+1, with no digest to replay against
//
// The last is the migration edge. One ingest is one aggregate record, so the
// arithmetic is what lets ingest continue against legacy evidence instead of
// restarting the count and double-aggregating everything already stored.
func (s *SQLiteStore) EvaluationIngestState(
	ctx context.Context, id EvaluationRunID,
) (EvaluationIngestState, error) {
	var state EvaluationIngestState
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		state, err = ingestState(ctx, sqlQuerier{tx}, id)
		return err
	})
	if err != nil {
		return EvaluationIngestState{}, err
	}
	return state, nil
}

func ingestState(
	ctx context.Context, q evidenceQuerier, id EvaluationRunID,
) (EvaluationIngestState, error) {
	// The run must exist: a cursor for a run that does not is not a fresh
	// start, it is a dangling reference.
	if _, err := loadRun(ctx, q, id); err != nil {
		return EvaluationIngestState{}, err
	}

	var nextSequence, lastDigest string
	err := q.queryRow(ctx, q.rebind(
		`SELECT next_sequence, last_digest FROM `+tableIngestState+` WHERE run_id = ?`),
		string(id)).Scan(&nextSequence, &lastDigest)

	switch {
	case q.noRows(err):
		return derivedIngestState(ctx, q, id)
	case err != nil:
		return EvaluationIngestState{}, fmt.Errorf("platform: load ingest state: %w", err)
	}

	sequence, err := parseUint64Text("next_sequence", nextSequence)
	if err != nil {
		return EvaluationIngestState{}, err
	}
	if sequence == 0 {
		return EvaluationIngestState{}, fmt.Errorf(
			"%w: run %s has ingest sequence 0", ErrStoreCorrupt, preview(string(id)))
	}
	// A row here was written by the commit path, which always records a
	// digest. An empty one cannot have been produced legitimately.
	if err := validatePersistedDigest("last_digest", lastDigest); err != nil {
		return EvaluationIngestState{}, err
	}

	// The cursor and the evidence it describes must agree. Disagreement means
	// one of them was written without the other, and there is no principled
	// way to choose which is right.
	aggregate, snapshot, err := loadEvidence(ctx, q, id)
	switch {
	case errors.Is(err, ErrStoreNotFound):
		return EvaluationIngestState{}, fmt.Errorf(
			"%w: run %s has an ingest cursor but no evidence", ErrStoreCorrupt, preview(string(id)))
	case err != nil:
		return EvaluationIngestState{}, err
	}
	expected, err := initialSequenceFor(aggregate.RecordCount())
	if err != nil {
		return EvaluationIngestState{}, fmt.Errorf("%w: run %s: %w",
			ErrStoreCorrupt, preview(string(id)), err)
	}
	if sequence != expected {
		return EvaluationIngestState{}, fmt.Errorf(
			"%w: run %s cursor expects sequence %d but holds %d records",
			ErrStoreCorrupt, preview(string(id)), sequence, aggregate.RecordCount())
	}

	return EvaluationIngestState{
		nextSequence:             sequence,
		lastDigest:               lastDigest,
		recordCount:              aggregate.RecordCount(),
		behaviorObservationCount: snapshot.ObservationCount(),
		distinctBehaviorCount:    snapshot.DistinctBehaviorCount(),
		behaviorComplete:         snapshot.Complete(),
	}, nil
}

// derivedIngestState computes a cursor for a run that has none.
func derivedIngestState(
	ctx context.Context, q evidenceQuerier, id EvaluationRunID,
) (EvaluationIngestState, error) {
	aggregate, snapshot, err := loadEvidence(ctx, q, id)
	switch {
	case errors.Is(err, ErrStoreNotFound):
		// A run that has never ingested: no cursor, no evidence, and an empty
		// snapshot is complete rather than saturated.
		return EvaluationIngestState{nextSequence: 1, behaviorComplete: true}, nil
	case err != nil:
		return EvaluationIngestState{}, err
	}

	next, err := initialSequenceFor(aggregate.RecordCount())
	if err != nil {
		return EvaluationIngestState{}, err
	}
	// No digest: this code never saw the record that produced the evidence,
	// and inventing one would manufacture proof a retry is identical. This is
	// the one legitimate empty digest in the system.
	return EvaluationIngestState{
		nextSequence:             next,
		recordCount:              aggregate.RecordCount(),
		behaviorObservationCount: snapshot.ObservationCount(),
		distinctBehaviorCount:    snapshot.DistinctBehaviorCount(),
		behaviorComplete:         snapshot.Complete(),
	}, nil
}

// CommitEvaluationIngest writes evidence and cursor in one transaction.
func (s *SQLiteStore) CommitEvaluationIngest(
	ctx context.Context, commit EvaluationIngestCommit,
) (EvaluationIngestCommitResult, error) {
	if err := validateEvidencePair(commit.Aggregate, commit.Snapshot); err != nil {
		return EvaluationIngestCommitResult{}, err
	}
	if err := validatePersistedDigest("record digest", commit.RecordDigest); err != nil {
		return EvaluationIngestCommitResult{}, err
	}
	if err := validateCommitObservation(commit); err != nil {
		return EvaluationIngestCommitResult{}, err
	}
	next, err := nextSequenceAfter(commit.Sequence)
	if err != nil {
		return EvaluationIngestCommitResult{}, err
	}
	if commit.Sequence != commit.PreviousNextSequence {
		return EvaluationIngestCommitResult{}, fmt.Errorf(
			"%w: commit carries sequence %d against cursor %d",
			ErrIngestSequence, commit.Sequence, commit.PreviousNextSequence)
	}

	runID := commit.Aggregate.RunID()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return EvaluationIngestCommitResult{}, fmt.Errorf("platform: commit evaluation ingest: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	// Re-read the cursor inside the transaction. Two requests racing the same
	// sequence both computed against the same view; only the one whose view
	// still matches durable state may apply.
	current, err := ingestState(ctx, sqlQuerier{tx}, runID)
	if err != nil {
		return EvaluationIngestCommitResult{}, err
	}

	if current.NextSequence() != commit.PreviousNextSequence {
		// The cursor moved while this request was computing evidence. That
		// has two causes and only this transaction can tell them apart.
		//
		// If the cursor advanced past exactly this sequence and records this
		// exact digest, another request committed the same logical record
		// first. That is the retry contract working, not a conflict —
		// reporting an error here would make a successful concurrent retry
		// indistinguishable from a real failure.
		//
		// Anything else moved for a different reason and stays a conflict.
		if current.NextSequence() == next && current.LastDigest() == commit.RecordDigest {
			// The winning request already retained this observation, so this
			// one must not — reporting its history rather than writing a
			// second row is the same rule the counts above follow.
			history, err := observationHistoryFor(ctx, sqlQuerier{tx}, runID)
			if err != nil {
				return EvaluationIngestCommitResult{}, err
			}
			return EvaluationIngestCommitResult{
				Disposition:      EvaluationIngestAlreadyCommitted,
				NextSequence:     current.NextSequence(),
				RecordCount:      current.RecordCount(),
				BehaviorComplete: current.BehaviorComplete(),
				History:          history,
			}, nil
		}
		return EvaluationIngestCommitResult{}, fmt.Errorf(
			"%w: run %s now expects sequence %d, not %d",
			ErrIngestSequence, preview(string(runID)),
			current.NextSequence(), commit.PreviousNextSequence)
	}

	// The run must exist and agree, exactly as a direct evidence save requires.
	run, err := loadRun(ctx, sqlQuerier{tx}, runID)
	if err != nil {
		return EvaluationIngestCommitResult{}, err
	}

	// And it must still be running, checked *here* rather than only in the
	// service. The service's preflight happens before the evidence is
	// computed, so a completion committing in between would otherwise let
	// this write land after the run became terminal — leaving a completed
	// evaluation whose evidence kept growing. Whichever of the two commits
	// first wins; what must never happen is completion first, ingest after.
	if run.Status() != RunRunning {
		return EvaluationIngestCommitResult{}, fmt.Errorf(
			"%w: run %s is %s, records are accepted only while running",
			ErrEvaluationState, preview(string(runID)), run.Status())
	}

	if run.CandidateID() != commit.Aggregate.CandidateID() ||
		run.Environment() != commit.Aggregate.Environment() ||
		run.BehavioralProfile() != commit.Aggregate.BehavioralProfile() {
		return EvaluationIngestCommitResult{}, fmt.Errorf(
			"%w: evidence identity does not match stored run %s",
			ErrStoreConflict, preview(string(runID)))
	}

	if err := checkEvidenceNotStale(ctx, sqlQuerier{tx}, commit.Aggregate, commit.Snapshot); err != nil {
		return EvaluationIngestCommitResult{}, err
	}
	if err := s.writeEvidence(ctx, tx, commit.Aggregate, commit.Snapshot); err != nil {
		return EvaluationIngestCommitResult{}, err
	}

	// Task 067's history row, written here rather than beside this
	// transaction. An observation with no aggregate to belong to, or an
	// aggregate whose history is short by one and reports itself complete,
	// are exactly the silent failures this commit exists to prevent.
	history, err := retainObservation(ctx, tx, runID, commit.Observation)
	if err != nil {
		return EvaluationIngestCommitResult{}, err
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO `+tableIngestState+` (run_id, next_sequence, last_digest)
		 VALUES (?, ?, ?)
		 ON CONFLICT(run_id) DO UPDATE SET
			next_sequence = excluded.next_sequence,
			last_digest = excluded.last_digest`,
		string(runID), uint64Text(next), commit.RecordDigest); err != nil {
		return EvaluationIngestCommitResult{}, fmt.Errorf("platform: commit ingest cursor: %w", err)
	}

	// Evidence and cursor become durable together, or neither does.
	if err := tx.Commit(); err != nil {
		return EvaluationIngestCommitResult{}, fmt.Errorf("platform: commit evaluation ingest: %w", err)
	}

	return EvaluationIngestCommitResult{
		Disposition:      EvaluationIngestCommitted,
		NextSequence:     next,
		RecordCount:      commit.Aggregate.RecordCount(),
		BehaviorComplete: commit.Snapshot.Complete(),
		History:          history,
	}, nil
}

// retainObservation writes one observation and advances the run's history row,
// inside the caller's transaction.
//
// Returns what the history is afterwards, read from the same transaction that
// decided it — a caller that read it back separately could observe a third
// request's state, which is the tear EvaluationIngestState removes for the
// cursor.
func retainObservation(
	ctx context.Context, tx *sql.Tx, runID EvaluationRunID, o Observation,
) (ObservationHistory, error) {
	present, retained, complete, err := loadObservationHistoryRow(ctx, sqlQuerier{tx}, runID)
	if err != nil {
		return ObservationHistory{}, err
	}

	plan := planObservationRetention(present, retained, complete, o.Sequence)

	if plan.Insert {
		columns := observationInsertColumns()
		placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(columns)), ", ")
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO `+tableObservations+` (`+strings.Join(columns, ", ")+`)
			 VALUES (`+placeholders+`)`,
			observationInsertArgs(runID, o)...); err != nil {
			return ObservationHistory{}, fmt.Errorf("platform: retain observation: %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO `+tableObservationHistory+` (run_id, retained_count, complete)
		 VALUES (?, ?, ?)
		 ON CONFLICT(run_id) DO UPDATE SET
			retained_count = excluded.retained_count,
			complete = excluded.complete`,
		string(runID), uint64Text(plan.Retained), boolInt(plan.Complete)); err != nil {
		return ObservationHistory{}, fmt.Errorf("platform: record observation history: %w", err)
	}

	return NewObservationHistory(true, plan.Retained, plan.Complete, 0), nil
}

// RunObservations returns one bounded page of a run's retained history.
//
// Inside a transaction, although it only reads. The page is three statements —
// the history row, the record count and the observation rows — and run against
// the pool the connection is released between each one, so a concurrent ingest
// can commit into the gap and the page ends up describing no moment that ever
// existed. SetMaxOpenConns(1) does not prevent this: it serializes the
// statements without joining them.
//
// A SQLite read transaction holds its snapshot for its whole life, which is the
// property being bought here. It is rolled back rather than committed because
// nothing was written and a rollback says so; committing a read would work
// identically and read as though something had changed.
func (s *SQLiteStore) RunObservations(
	ctx context.Context, id EvaluationRunID, after uint64, limit int,
) (ObservationPage, error) {
	return s.FindObservations(ctx, id, ObservationFilter{}, after, limit)
}

// FindObservations returns one bounded page of the observations supporting a
// finding, filtered in storage and read under the same snapshot.
func (s *SQLiteStore) FindObservations(
	ctx context.Context, id EvaluationRunID, filter ObservationFilter,
	after uint64, limit int,
) (ObservationPage, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ObservationPage{}, fmt.Errorf("platform: read observations: %w", err)
	}
	// Covers the error paths and a panic. A rollback after the deferred one has
	// already run is a no-op, so the explicit call below is safe to repeat.
	defer tx.Rollback() //nolint:errcheck // read-only; nothing to lose on rollback

	page, err := runObservationPage(ctx, sqlQuerier{tx}, id, filter, after, limit)
	if err != nil {
		return ObservationPage{}, err
	}
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return ObservationPage{}, fmt.Errorf("platform: read observations: %w", err)
	}
	return page, nil
}

// RecentScenarioExecutions lists a project's executions newest first (task 102).
func (s *SQLiteStore) RecentScenarioExecutions(
	ctx context.Context, filter ScenarioExecutionFilter, after RecencyCursor, limit int,
) ([]RecentScenarioExecution, error) {
	return queryRecentScenarioExecutions(ctx, sqlQuerier{s.db}, filter, after, limit)
}

// RecentEvaluationRuns lists runs newest first within one scope (task 101).
func (s *SQLiteStore) RecentEvaluationRuns(
	ctx context.Context, scope RunScope, after RecencyCursor, limit int,
) ([]RecentRun, error) {
	return queryRecentRuns(ctx, sqlQuerier{s.db}, scope, after, limit)
}

// RecentEvaluationRunPage reads a recent-runs page and its scope's status
// counts in one read transaction (task 110), so both describe one instant.
func (s *SQLiteStore) RecentEvaluationRunPage(
	ctx context.Context, scope RunScope, after RecencyCursor, limit int,
) (RecentRunPage, error) {
	var page RecentRunPage
	err := s.readSnapshot(ctx, "read recent runs", func(q sqlQuerier) error {
		var err error
		page, err = queryRecentRunPage(ctx, q, scope, after, limit)
		return err
	})
	return page, err
}

// ProjectPromotionPage reads a promotion page and its project's outcome
// counts in one read transaction (task 110).
func (s *SQLiteStore) ProjectPromotionPage(
	ctx context.Context, projectID ProjectID, after PromotionID, limit int,
) (ProjectPromotionPage, error) {
	if err := validatePromotionPage(after, limit); err != nil {
		return ProjectPromotionPage{}, err
	}
	var page ProjectPromotionPage
	err := s.readSnapshot(ctx, "read promotions", func(q sqlQuerier) error {
		var err error
		page, err = queryProjectPromotionPage(ctx, q, projectID, after, limit)
		return err
	})
	return page, err
}

// readSnapshot runs fn's queries inside one read transaction, the discipline
// RunTraces follows: every statement fn makes sees the same database state.
func (s *SQLiteStore) readSnapshot(ctx context.Context, what string, fn func(q sqlQuerier) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: %s: %w", what, err)
	}
	defer tx.Rollback() //nolint:errcheck // read-only; nothing to lose on rollback

	if err := fn(sqlQuerier{tx}); err != nil {
		return err
	}
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return fmt.Errorf("platform: %s: %w", what, err)
	}
	return nil
}

// RunSessions is RunTraces over the session column (task 103).
func (s *SQLiteStore) RunSessions(
	ctx context.Context, id EvaluationRunID, after uint64, limit int,
) (TracePage, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TracePage{}, fmt.Errorf("platform: read sessions: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // read-only; nothing to lose on rollback

	page, err := runCorrelationPage(ctx, sqlQuerier{tx}, correlationSession, id, after, limit)
	if err != nil {
		return TracePage{}, err
	}
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return TracePage{}, fmt.Errorf("platform: read sessions: %w", err)
	}
	return page, nil
}

// RunTraces returns one bounded page of the traces in a run's retained
// history (task 100), under the same read transaction discipline as
// FindObservations: the history state and the rows describe one instant.
func (s *SQLiteStore) RunTraces(
	ctx context.Context, id EvaluationRunID, after uint64, limit int,
) (TracePage, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TracePage{}, fmt.Errorf("platform: read traces: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // read-only; nothing to lose on rollback

	page, err := runTracePage(ctx, sqlQuerier{tx}, id, after, limit)
	if err != nil {
		return TracePage{}, err
	}
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return TracePage{}, fmt.Errorf("platform: read traces: %w", err)
	}
	return page, nil
}

// ---------------------------------------------------------------------
// Scenario executions (schema v9)
// ---------------------------------------------------------------------

// CreateScenarioExecution stores a running execution.
func (s *SQLiteStore) CreateScenarioExecution(ctx context.Context, execution ScenarioExecution) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: create scenario execution: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	if err := insertScenarioExecution(ctx, sqlExecQuerier{tx}, execution); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platform: create scenario execution: %w", err)
	}
	return nil
}

// ScenarioExecution loads one execution with its associations, from one
// snapshot.
func (s *SQLiteStore) ScenarioExecution(ctx context.Context, id ScenarioExecutionID) (ScenarioExecution, error) {
	if id == "" {
		return ScenarioExecution{}, fmt.Errorf("%w: scenario execution id is empty", ErrInvalidID)
	}
	var out ScenarioExecution
	err := s.readScenarioExecutions(ctx, func(q sqlQuerier) error {
		var err error
		out, err = loadScenarioExecution(ctx, q, id)
		return err
	})
	return out, err
}

// readScenarioExecutions runs fn's queries inside one read transaction.
//
// An execution is read in two queries — its row, then its associations — and
// a completion writes both. Outside a transaction a completion can commit
// between the two, and the reader pairs a running row with completed
// associations, which restore refuses as corrupt in a database that is not.
// SetMaxOpenConns(1) does not close that gap: the connection returns to the
// pool between statements, and the completing writer takes it. A transaction
// holds the connection, and SQLite's read snapshot, for every query fn makes —
// the pattern FindObservations uses for the same reason.
//
// The deferred rollback covers errors, cancellation and panics; the explicit
// one reports a failure to end the transaction on the success path.
func (s *SQLiteStore) readScenarioExecutions(ctx context.Context, fn func(q sqlQuerier) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("platform: read scenario execution: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // read-only; nothing to lose on rollback

	if err := fn(sqlQuerier{tx}); err != nil {
		return err
	}
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return fmt.Errorf("platform: read scenario execution: %w", err)
	}
	return nil
}

// CompleteScenarioExecution completes a running execution in one write
// transaction. Writing the project row is the first write, so the transaction
// holds SQLite's write intent before the sequence is read — the BEGIN
// IMMEDIATE equivalent CreateEnvironment uses.
func (s *SQLiteStore) CompleteScenarioExecution(
	ctx context.Context, id ScenarioExecutionID,
	repetitions []ScenarioRepetition, gate ScenarioGateRecord, at time.Time,
) (ScenarioExecution, error) {
	if id == "" {
		return ScenarioExecution{}, fmt.Errorf("%w: scenario execution id is empty", ErrInvalidID)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ScenarioExecution{}, fmt.Errorf("platform: complete scenario execution: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	completed, err := completeScenarioExecutionTx(ctx, sqlExecQuerier{tx}, id, repetitions, gate, at)
	if err != nil {
		return ScenarioExecution{}, err
	}
	if err := tx.Commit(); err != nil {
		return ScenarioExecution{}, fmt.Errorf("platform: complete scenario execution: %w", err)
	}
	return completed, nil
}

// FailScenarioExecution fails a running execution.
func (s *SQLiteStore) FailScenarioExecution(
	ctx context.Context, id ScenarioExecutionID, at time.Time,
) (ScenarioExecution, error) {
	if id == "" {
		return ScenarioExecution{}, fmt.Errorf("%w: scenario execution id is empty", ErrInvalidID)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ScenarioExecution{}, fmt.Errorf("platform: fail scenario execution: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	failed, err := failScenarioExecutionTx(ctx, sqlExecQuerier{tx}, id, at)
	if err != nil {
		return ScenarioExecution{}, err
	}
	if err := tx.Commit(); err != nil {
		return ScenarioExecution{}, fmt.Errorf("platform: fail scenario execution: %w", err)
	}
	return failed, nil
}

// LatestCompletedScenarioExecution returns what `last` names in this scope,
// choosing and loading it from one snapshot.
// RunProvenance reads what the executions that ran these runs recorded,
// from one snapshot.
func (s *SQLiteStore) RunProvenance(
	ctx context.Context, runIDs []EvaluationRunID,
) (map[EvaluationRunID][]SideProvenance, bool, error) {
	var (
		out      map[EvaluationRunID][]SideProvenance
		complete bool
	)
	err := s.readScenarioExecutions(ctx, func(q sqlQuerier) error {
		var err error
		out, complete, err = loadRunProvenance(ctx, q, runIDs)
		return err
	})
	return out, complete, err
}

func (s *SQLiteStore) LatestCompletedScenarioExecution(
	ctx context.Context, scenarioName string, scope ScenarioScope,
) (ScenarioExecution, error) {
	var out ScenarioExecution
	err := s.readScenarioExecutions(ctx, func(q sqlQuerier) error {
		id, err := latestCompletedScenarioExecutionID(ctx, q, scenarioName, scope)
		if err != nil {
			return err
		}
		out, err = loadScenarioExecution(ctx, q, id)
		return err
	})
	return out, err
}
