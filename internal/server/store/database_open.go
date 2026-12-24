package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"gpuworks.ai/gpuworks/internal/securefile"
	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/sqliteutil"
)

// Open connects to SQLite (pure-Go driver) and runs migrations.
// dsn "" or ":memory:" opens an in-memory database (used by tests).
// Files are owner-only unless the caller supplies a verified service-group policy.
func Open(dsn string, b *bus.Bus, policies ...securefile.Policy) (*Store, error) {
	return OpenWith(dsn, b, OpenOptions{Policies: policies})
}

// writerBusyTimeout is how long a write waits for another process to release
// the write lock.
const writerBusyTimeout = 5 * time.Second

// busyTimeout is the statement that makes a connection wait that long.
func busyTimeout(d time.Duration) string {
	return fmt.Sprintf("PRAGMA busy_timeout=%d", d.Milliseconds())
}

// OpenOptions are what OpenWith takes beyond the database and the bus.
type OpenOptions struct {
	// Policies are the file policies Open takes.
	Policies []securefile.Policy
	// Extensions are the schemas of the extensions a separately built server
	// adds. They run after the core migrations, each step in its own
	// transaction with its marker; ExtensionTables then hands out their
	// tables. None leaves the database exactly as Open does.
	Extensions []MigrationSet
	// Backend is the database the runtime opens (OpenRuntimeWith,
	// OpenExpandedRuntimeWith) run on; the zero value is SQLite. Open and
	// OpenWith are SQLite whatever it says.
	Backend RuntimeBackend
	// Audit makes the store keep audit events (ADR 0104): its database gets
	// the audit table and marker, and from then on opens only with Audit.
	// SQLite only: the runtime opens refuse it on a replicated Backend.
	Audit bool
	// AuditStorage keeps the audit events instead of the main database; nil
	// is the main database. It needs Audit.
	AuditStorage auditlog.Storage
	// Release runs once a Store that OpenMaintenance (or a maintenance read)
	// returned has closed, or when the open fails: the command line hangs the
	// data directory's server.lock on it, so the lock outlives the database.
	// The other opens ignore it.
	Release func()
}

// OpenWith is Open with extension schemas.
func OpenWith(dsn string, b *bus.Bus, o OpenOptions) (result *Store, err error) {
	defer func() { err = sqliteutil.WrapOpenError(dsn, err) }()
	if err := errors.Join(validateMigrationSets(o.Extensions), o.validateAudit()); err != nil {
		return nil, err
	}
	if err := refuseBesideReplica(dsn); err != nil {
		return nil, err
	}
	policies := o.Policies
	inMemory := isInMemoryDSN(dsn)
	s := &Store{Bus: b, storeState: &storeState{audit: newAuditState(o)}}
	defer func() {
		if result == nil {
			err = errors.Join(err, s.Close())
		}
	}()
	if err := s.prepareDatabase(dsn, policies...); err != nil {
		return nil, err
	}
	if dsn == "" {
		dsn = "file::memory:?cache=shared"
	}
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger:  logger.Default.LogMode(logger.Silent),
		NowFunc: func() time.Time { return time.Now().UTC() },
	})
	s.db = gdb
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	watchDatabase(gdb)
	// SQLite: one writer. Keep a small pool and enable WAL for concurrent reads.
	sqlDB, err := gdb.DB()
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxOpenConns(1)
	gdb.Exec("PRAGMA journal_mode=WAL;")
	// WAL + NORMAL fsyncs at checkpoints instead of at every commit. Under WAL
	// the worst case is losing the most recent commits to an OS crash, never a
	// corrupt database - and the control plane's writes are agent reports that
	// the next reconnect replays anyway. FULL made every status report wait on
	// a disk flush, which is what let progress traffic block node heartbeats.
	// The observability stores (tsdb, logstore) already run this way.
	gdb.Exec("PRAGMA synchronous=NORMAL;")
	gdb.Exec(busyTimeout(writerBusyTimeout))
	if err := checkAuditMarker(gdb, o.Audit); err != nil {
		return nil, err
	}

	if !inMemory {
		// Opened with mode=ro (belt) and query_only (braces, see readOnlyDSN)
		// so the read pool can never write even by accident — a bug that
		// routed a write through reader() should fail loudly at the
		// connection level, not silently succeed and let two pools drift.
		//
		// This must come after the writer above has already run its pragmas:
		// those force sqlite to actually create the database file (and,
		// under journal_mode=WAL, the -wal/-shm sidecars) on disk. Opening a
		// mode=ro connection to a path that does not exist yet fails with
		// SQLITE_CANTOPEN — mode=ro can only ever open an existing file, never
		// create one — so the writer's side effects are a hard prerequisite
		// here, not just a matter of establishing WAL first.
		readGDB, err := gorm.Open(sqlite.Open(readOnlyDSN(dsn)), &gorm.Config{
			Logger:  logger.Default.LogMode(logger.Silent),
			NowFunc: func() time.Time { return time.Now().UTC() },
		})
		s.readDB = readGDB
		if err != nil {
			return nil, fmt.Errorf("open sqlite (read pool): %w", sqliteutil.WrapOpenError(readOnlyDSN(dsn), err))
		}
		watchDatabase(readGDB)
		readSQLDB, err := readGDB.DB()
		if err != nil {
			return nil, err
		}
		// A handful of concurrent readers, never the writer's single
		// connection: WAL lets them run alongside an in-flight write without
		// blocking on it.
		readSQLDB.SetMaxOpenConns(4)
	}
	migrate := s.migrate
	if inMemory {
		migrate = s.migrateInMemory
	}
	if err := migrate(); err != nil {
		return nil, err
	}
	if err := migrateNamespaces(s.db, o.Extensions); err != nil {
		return nil, err
	}
	s.extensions = append([]MigrationSet(nil), o.Extensions...)
	if err := verifyDatabase(dsn, policies...); err != nil {
		return nil, err
	}
	if err := s.EnsureTerminalSettings(); err != nil {
		return nil, err
	}
	if err := s.EnsureDeploymentPolicy(); err != nil {
		return nil, err
	}
	// Terminal sessions live only as long as the process that serves them, so any
	// record still marked open here belongs to a previous run and would otherwise
	// claim to be live forever.
	if _, err := s.CloseOrphanTerminalSessions(); err != nil {
		return nil, err
	}
	return s, nil
}

// DB exposes the raw handle to tests. Production code outside the store goes
// through Store's methods (or CloudLedger); the architecture check holds its
// non-test callers at zero (store_db_accessor_callers). It is the store's own
// handle, not a copy, so a test that swaps its pool or callbacks changes the
// store's; the dynamic tenant check (ADR 0094 decision 5) leaves alone the
// statements a test file issues on it.
func (s *Store) DB() *gorm.DB { return s.db }

// ReadinessDB exposes to tests the handle CheckBusinessReads reads through:
// the replicated database's readiness pool (ADR 0109 decision 14), or the
// store's own handle where there is none. Like DB, it is for tests only:
// production code outside the store goes through Store's methods and never
// calls it; the architecture check holds its non-test callers at zero with
// DB's (store_db_accessor_callers).
func (s *Store) ReadinessDB() *gorm.DB { return s.readinessHandle() }

// ReadDB exposes to tests the handle pure-read Store methods read through:
// the dedicated read pool (SQLite WAL mode=ro or replicated db.Read), or the
// store's own handle where there is none (in-memory SQLite). Like DB and
// ReadinessDB, it is for tests only: production code outside the store goes
// through Store's methods and never calls it; the architecture check holds its
// non-test callers at zero with DB's (store_db_accessor_callers).
func (s *Store) ReadDB() *gorm.DB { return s.reader() }

// Close releases the underlying SQLite connection pool. Applications usually
// keep a Store for their entire process lifetime, while tests may create
// several in-memory stores with the same named shared-cache DSN (for example
// under go test -count). Closing the pool is what allows SQLite to discard
// that shared in-memory database between test runs.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	defer s.releaseDatabase()
	// A zero Store has no shared state, so no stop report and no backend:
	// only the pools it was handed are closed.
	state := s.storeState != nil
	// A stopping member's summary of what its stop gave up.
	if state {
		s.audit.close()
		s.platformTokens.close()
		s.writerGuard.reportStop()
	}
	// A replicated store has a third pool; the pools may also be shared.
	pools, closeErr := rawPools(s.schedulingDB, s.readDB, s.db)
	for _, pool := range pools {
		closeErr = errors.Join(closeErr, pool.Close())
	}
	// The runtime lease and a replicated backend outlive the pools: nothing
	// else may own the database until its connections are gone.
	if state && s.closeBackend != nil {
		closeErr = errors.Join(closeErr, s.closeBackend())
		s.closeBackend = nil
	}
	return closeErr
}

// rawPools returns the distinct database/sql pools under dbs, skipping a nil
// one, with the errors of those it could not get. It is the one way the
// Store reaches its own raw pools after opening them, for what is not a
// statement: closing them, and bounding a stopping member's leader waits
// (BoundForStop). A statement goes through the guarded pool.
func rawPools(dbs ...*gorm.DB) ([]*sql.DB, error) {
	seen := map[*sql.DB]bool{}
	var out []*sql.DB
	var errs error
	for _, db := range dbs {
		if db == nil {
			continue
		}
		pool, err := db.DB()
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		if !seen[pool] {
			seen[pool] = true
			out = append(out, pool)
		}
	}
	return out, errs
}
