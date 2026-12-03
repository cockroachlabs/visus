// Copyright 2026 Cockroach Labs Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build integration

package collection

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/field-eng-powertools/semver"
	"github.com/cockroachlabs/visus/internal/collector"
	"github.com/cockroachlabs/visus/internal/database"
	"github.com/cockroachlabs/visus/internal/testutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
)

// exampleCase describes how to exercise one examples/*.yaml collection
// against a real cluster.
type exampleCase struct {
	// file is the YAML file name under examples/.
	file string
	// setupPermission grants the privileges the query needs on top of the
	// ones "visus init" provisions, and must match the privileges documented
	// at the top of the YAML file. user is the per-test visus role; admin is
	// connected to the scratch database. Nil when the baseline is enough.
	setupPermission func(ctx context.Context, t *testing.T, admin database.Connection, user string)
	// setup prepares the database state the query needs. admin is a
	// read-write connection to a fresh scratch database; ro is the same
	// database as the visus role, with crdb_internal access (see
	// unsafeInternalsPool).
	setup func(ctx context.Context, t *testing.T, admin, ro database.Connection)
	// requireData requires at least one non-NULL metric sample. When false,
	// the query only needs to run without a SQL or column-count error.
	requireData bool
	// minVersion skips the case on older clusters, e.g. "v26.2.0".
	minVersion string
}

// exampleCases lists every examples/*.yaml file that is actually a
// collection. latency.yaml (a histogram config, no query field) and
// dashboard.json (a Grafana export) are omitted since they'd fail unmarshal.
var exampleCases = []exampleCase{
	{file: "blocking_statements.yaml", setup: setupContention, requireData: true},
	{file: "contended_tables.yaml", setupPermission: grantSelectOnTables, setup: setupContention,
		requireData: true},
	{file: "changefeed_health.yaml", setupPermission: grantViewJob, setup: setupChangefeed, requireData: true},
	// system.protected_ts_records is normally populated by a paused job;
	// not verified live yet, so just check the query runs.
	{file: "protected_ts.yaml", setupPermission: grantViewSystemTable, setup: setupPlainTable,
		requireData: false},
	// On CockroachDB v26.3+, write buffering can keep an open write from
	// showing up as a replicated intent, so only check the query runs.
	{file: "intents.yaml", setupPermission: grantSelectOnTables, setup: setupPlainTable,
		requireData: false},
	{file: "inflight.yaml", setup: setupInflightQuery, requireData: true},
	{file: "index_usage.yaml", setupPermission: grantSelectOnTables, setup: setupPlainTable,
		requireData: true},
	{file: "tables.yaml", setupPermission: grantSelectOnTables, setup: setupPlainTable,
		requireData: true},
	// estimated_row_count is populated by an async stats job that stayed
	// NULL for 6+ seconds in testing, so only check the query runs.
	{file: "tables_rows.yaml", setup: setupPlainTable, requireData: false},
	// garbage_percent > 0 AND total_bytes > 1MiB needs several MiB of real
	// MVCC garbage; too expensive for now, so only check the query runs.
	{file: "table_mvcc.yaml", setupPermission: grantViewSystemTable, setup: setupPlainTable,
		requireData: false},
	{file: "table_mvcc_node.yaml", setupPermission: grantViewSystemTable, setup: setupPlainTable,
		requireData: false},
	{file: "sqlactivity.yaml", setup: setupNodeStatementStats, requireData: true},
	{file: "sqlefficiency.yaml", setup: setupNodeStatementStats, requireData: true},
	{file: "cluster_sqlactivity.yaml", setupPermission: grantViewSystemTable,
		setup: setupPersistedStatementStats, requireData: true},
	{file: "stmt_top_time.yaml", setupPermission: grantViewSystemTable,
		setup: setupPersistedStatementStats, requireData: true, minVersion: "v26.2.0"},
	{file: "stmt_top_time_supported.yaml", setup: setupSupportedStatementStats,
		requireData: true, minVersion: "v26.4.0"},
	{file: "stmt_read_efficiency.yaml", setupPermission: grantViewSystemTable,
		setup: setupPersistedStatementStats, requireData: true, minVersion: "v26.2.0"},
	{file: "stmt_plans.yaml", setupPermission: grantViewSystemTable,
		setup: setupPlanChange, requireData: true, minVersion: "v26.2.0"},
	{file: "stmt_new_fingerprints.yaml", setupPermission: grantViewSystemTable,
		setup: setupPersistedStatementStats, requireData: true, minVersion: "v26.4.0"},
	{file: "stmt_new_fingerprints_v26_2.yaml", setupPermission: grantViewSystemTable,
		setup: setupPersistedStatementStats, requireData: true, minVersion: "v26.2.0"},
	{file: "ash_wait_events.yaml", setup: setupActiveSession, requireData: true,
		minVersion: "v26.2.0"},
	{file: "ash_top_statements.yaml", setup: setupActiveSession, requireData: true,
		minVersion: "v26.2.0"},
	{file: "ash_coverage.yaml", setup: setupActiveSession, requireData: true,
		minVersion: "v26.2.0"},
}

// statsFlushOnce lowers sql.stats.flush.interval once per run, since
// cluster_sqlactivity.yaml needs the persisted stats table (default flush:
// 10 minutes), unlike sqlactivity.yaml/sqlefficiency.yaml's in-memory stats.
var statsFlushOnce sync.Once

// ashEnabledOnce turns on active session history, which is off by default
// before v26.3.
var ashEnabledOnce sync.Once

// contentionResolutionOnce lowers sql.contention.event_store.resolution_interval
// (default 30s) once per run so setupContention's events resolve quickly.
var contentionResolutionOnce sync.Once

// TestExamples runs every collection in examples/ against a real
// CockroachDB cluster, catching query/schema drift that mocked-rows tests
// (collector_test.go) can't.
func TestExamples(t *testing.T) {
	for _, tc := range exampleCases {
		t.Run(tc.file, func(t *testing.T) {
			runExampleCase(t, tc)
		})
	}
}

func runExampleCase(t *testing.T, tc exampleCase) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r := require.New(t)

	data, err := os.ReadFile(filepath.Join(examplesDir(t), tc.file))
	r.NoError(err)
	coll, err := unmarshal(data)
	r.NoError(err)

	if tc.minVersion != "" {
		skipBelowVersion(ctx, t, tc.minVersion)
	}

	user := newVisusRole(ctx, t)
	admin, dbName := testutil.NewDatabase(ctx, t)
	if tc.setupPermission != nil {
		tc.setupPermission(ctx, t, admin, user)
	}

	ro, err := unsafeInternalsPool(ctx, userDBURL(user, dbName), testutil.SupportsAllowUnsafeInternals())
	r.NoError(err)
	defer ro.Close()

	tc.setup(ctx, t, admin, ro)

	registry := prometheus.NewRegistry()
	c, err := collector.FromCollection(coll, registry)
	r.NoError(err)
	r.NoError(c.Collect(ctx, ro))

	mfs, err := registry.Gather()
	r.NoError(err)
	if tc.requireData {
		r.True(hasSamples(mfs, coll.Name),
			"expected at least one sample for collection %q, got %+v", coll.Name, mfs)
	}
}

// examplesDir locates the repo's examples/ directory relative to this
// source file, so the test finds it regardless of the working directory
// "go test" is invoked from.
func examplesDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok, "runtime.Caller failed")
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "examples")
}

// skipBelowVersion skips the test if the shared cluster is older than
// minVersion.
func skipBelowVersion(ctx context.Context, t *testing.T, minVersion string) {
	t.Helper()
	r := require.New(t)
	conn, err := pgx.Connect(ctx, testutil.PGURL().String())
	r.NoError(err)
	defer conn.Close(ctx)
	var raw string
	r.NoError(conn.QueryRow(ctx, "SELECT version()").Scan(&raw))
	version, err := semver.ParseCockroachVersion(raw)
	r.NoError(err)
	if !version.MinVersion(semver.MustSemver(minVersion)) {
		t.Skipf("cluster %s is older than %s", version, minVersion)
	}
}

// userDBURL returns the shared cluster's connection URL for the given SQL
// user, pointed at dbName. The test cluster is insecure, so no password is
// needed.
func userDBURL(user, dbName string) string {
	u := testutil.PGURL()
	u.User = url.User(user)
	u.Path = "/" + dbName
	return u.String()
}

// invalidRoleChars matches everything that isn't safe to use unquoted in a
// CockroachDB role identifier.
var invalidRoleChars = regexp.MustCompile(`[^a-z0-9_]+`)

// newVisusRole creates a role holding exactly the privileges "visus init"
// provisions (internal/store/sql/ddl.sql), so that a collection needing more
// fails here the same way it would against a real deployment. Anything extra
// has to come from the case's setupPermission.
//
// Call it before creating the scratch database: a role can't be dropped while
// it still holds privileges, and t.Cleanup runs last-registered first.
func newVisusRole(ctx context.Context, t *testing.T) string {
	t.Helper()
	r := require.New(t)

	name := "visus_" + invalidRoleChars.ReplaceAllString(strings.ToLower(t.Name()), "_")
	admin, err := database.New(ctx, testutil.PGURL().String())
	r.NoError(err)
	_, err = admin.Exec(ctx, "CREATE USER IF NOT EXISTS "+name)
	r.NoError(err)
	_, err = admin.Exec(ctx, "ALTER ROLE "+name+" WITH VIEWACTIVITY")
	r.NoError(err)
	t.Cleanup(func() {
		// System privileges outlive the scratch database and block DROP ROLE.
		if _, err := admin.Exec(context.Background(), "REVOKE SYSTEM ALL FROM "+name); err != nil {
			t.Logf("revoking system privileges from role %s: %v", name, err)
		}
		if _, err := admin.Exec(context.Background(), "DROP ROLE IF EXISTS "+name); err != nil {
			t.Logf("dropping role %s: %v", name, err)
		}
	})
	return name
}

// grantViewJob lets the visus role see jobs it doesn't own, which
// [SHOW CHANGEFEED JOBS] otherwise hides.
func grantViewJob(ctx context.Context, t *testing.T, admin database.Connection, user string) {
	t.Helper()
	_, err := admin.Exec(ctx, "GRANT SYSTEM VIEWJOB TO "+user)
	require.NoError(t, err)
}

// grantSelectOnTables lets the visus role read the tables the case creates.
// CockroachDB v24.3 hides rows in crdb_internal.tables and
// cluster_contended_tables for tables the role can't read. Default privileges
// are used because setupPermission runs before the tables exist.
func grantSelectOnTables(
	ctx context.Context, t *testing.T, admin database.Connection, user string,
) {
	t.Helper()
	_, err := admin.Exec(ctx, "ALTER DEFAULT PRIVILEGES GRANT SELECT ON TABLES TO "+user)
	require.NoError(t, err)
}

// grantViewSystemTable lets the visus role read the system tables.
func grantViewSystemTable(
	ctx context.Context, t *testing.T, admin database.Connection, user string,
) {
	t.Helper()
	_, err := admin.Exec(ctx, "GRANT SYSTEM VIEWSYSTEMTABLE TO "+user)
	require.NoError(t, err)
}

// unsafeInternalsPool opens a pool like database.ReadOnly, but skips its
// follower-reads setting: follower reads are a few seconds stale by design,
// which would make a query against a scratch database created milliseconds
// earlier fail with a confusing "database does not exist" instead of
// actually running.
//
// If allowUnsafeInternals is true, it also sets allow_unsafe_internals on
// the connection, needed on CockroachDB v25.4+ to query crdb_internal (see
// testutil.SupportsAllowUnsafeInternals). Older series never gated
// crdb_internal access behind the setting, so there's nothing to enable.
func unsafeInternalsPool(
	ctx context.Context, url string, allowUnsafeInternals bool,
) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	if allowUnsafeInternals {
		cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, "set allow_unsafe_internals = true;")
			return err
		}
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// pollUntil polls cond until it returns true or timeout elapses. Unlike
// require/assert.Eventually, it doesn't leak a goroutine past a timeout.
func pollUntil(timeout, interval time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(interval)
	}
}

// hasSamples reports whether any metric family for the named collection has
// at least one sample, mirroring testCmd's own name-prefix filter.
func hasSamples(mfs []*dto.MetricFamily, collectionName string) bool {
	prefix := collectionName + "_"
	for _, mf := range mfs {
		if strings.HasPrefix(mf.GetName(), prefix) && len(mf.GetMetric()) > 0 {
			return true
		}
	}
	return false
}

// setupPlainTable creates a single scratch table with one row, enough for
// collections that just need any user table to exist (e.g. tables.yaml
// enumerates crdb_internal.tables cluster-wide).
func setupPlainTable(ctx context.Context, t *testing.T, admin, _ database.Connection) {
	t.Helper()
	r := require.New(t)
	_, err := admin.Exec(ctx, "CREATE TABLE t (id INT PRIMARY KEY, v STRING)")
	r.NoError(err)
	_, err = admin.Exec(ctx, "INSERT INTO t VALUES (1, 'a')")
	r.NoError(err)
}

// setupContention races two transactions over the same row, which
// CockroachDB records as a transaction contention event
// (blocking_statements.yaml and contended_tables.yaml both read from it).
// admin is pgxpool-backed, so the holder and the blocked statement get
// distinct physical connections automatically.
//
// The first contention event after cluster start always has an all-zero
// blocking_txn_fingerprint_id (unresolved), which blocking_statements.yaml
// filters out, so this retries until a resolved (non-zero) one appears.
func setupContention(ctx context.Context, t *testing.T, admin, ro database.Connection) {
	t.Helper()
	r := require.New(t)

	contentionResolutionOnce.Do(func() {
		_, err := admin.Exec(ctx, "SET CLUSTER SETTING sql.contention.event_store.resolution_interval = '1s'")
		r.NoError(err)
	})

	_, err := admin.Exec(ctx, "CREATE TABLE c (id INT PRIMARY KEY, v INT)")
	r.NoError(err)
	_, err = admin.Exec(ctx, "INSERT INTO c VALUES (1, 0)")
	r.NoError(err)

	for attempt := 0; attempt < 10; attempt++ {
		tx, err := admin.Begin(ctx)
		r.NoError(err)
		_, err = tx.Exec(ctx, "UPDATE c SET v = v + 1 WHERE id = 1")
		r.NoError(err)

		blocked := make(chan error, 1)
		go func() {
			_, err := admin.Exec(ctx, "UPDATE c SET v = v + 1 WHERE id = 1")
			blocked <- err
		}()
		time.Sleep(300 * time.Millisecond) // let the blocked statement start waiting
		r.NoError(tx.Commit(ctx))
		r.NoError(<-blocked)

		found := pollUntil(3*time.Second, 200*time.Millisecond, func() bool {
			var n int
			err := ro.QueryRow(ctx,
				"SELECT count(*) FROM crdb_internal.transaction_contention_events "+
					"WHERE encode(blocking_txn_fingerprint_id, 'hex') != '0000000000000000'").Scan(&n)
			return err == nil && n > 0
		})
		if found {
			return
		}
	}
	t.Fatal("expected a transaction contention event with a resolved blocking fingerprint")
}

// setupChangefeed creates a real running changefeed job, which
// changefeed_health.yaml reads via [SHOW CHANGEFEED JOBS].
func setupChangefeed(ctx context.Context, t *testing.T, admin, ro database.Connection) {
	t.Helper()
	r := require.New(t)

	// testserver clusters start with rangefeeds disabled.
	_, err := admin.Exec(ctx, "SET CLUSTER SETTING kv.rangefeed.enabled = true")
	r.NoError(err)

	_, err = admin.Exec(ctx, "CREATE TABLE cf (id INT PRIMARY KEY)")
	r.NoError(err)

	var jobID int64
	err = admin.QueryRow(ctx,
		"CREATE CHANGEFEED FOR TABLE cf INTO 'nodelocal://1/cf'").Scan(&jobID)
	r.NoError(err)

	r.True(pollUntil(5*time.Second, 200*time.Millisecond, func() bool {
		var n int
		err := ro.QueryRow(ctx,
			"SELECT count(*) FROM [SHOW CHANGEFEED JOBS] WHERE job_id = $1 AND status = 'running'",
			jobID).Scan(&n)
		return err == nil && n > 0
	}), "expected the changefeed job to be running")
}

// setupInflightQuery starts a long-running query on a separate connection
// so it's still executing (visible in crdb_internal.node_queries) when
// inflight.yaml's Collect call runs.
func setupInflightQuery(ctx context.Context, t *testing.T, admin, _ database.Connection) {
	t.Helper()
	go func() {
		_, _ = admin.Exec(ctx, "SELECT pg_sleep(3)")
	}()
	time.Sleep(300 * time.Millisecond) // let the background query start executing
}

// setupNodeStatementStats runs a representative query so it shows up in
// the in-memory crdb_internal.node_statement_statistics, which
// sqlactivity.yaml and sqlefficiency.yaml read directly (no flush delay).
func setupNodeStatementStats(ctx context.Context, t *testing.T, admin, ro database.Connection) {
	t.Helper()
	r := require.New(t)
	_, err := admin.Exec(ctx, "CREATE TABLE s (id INT PRIMARY KEY, v STRING)")
	r.NoError(err)
	_, err = admin.Exec(ctx, "INSERT INTO s VALUES (1, 'a')")
	r.NoError(err)
	_, err = admin.Exec(ctx, "SELECT v FROM s WHERE id = 1")
	r.NoError(err)

	r.True(pollUntil(5*time.Second, 200*time.Millisecond, func() bool {
		var n int
		err := ro.QueryRow(ctx,
			"SELECT count(*) FROM crdb_internal.node_statement_statistics "+
				"WHERE application_name NOT LIKE '$ internal-%'").Scan(&n)
		return err == nil && n > 0
	}), "expected node statement statistics for the test query")
}

// setupPersistedStatementStats waits for a query to reach the persisted
// system.statement_statistics table, which cluster_sqlactivity.yaml needs
// for its max(aggregated_ts) subquery.
func setupPersistedStatementStats(
	ctx context.Context, t *testing.T, admin, ro database.Connection,
) {
	t.Helper()
	persistStatement(ctx, t, admin, ro, "system.statement_statistics")
}

// setupSupportedStatementStats is setupPersistedStatementStats for roles
// without VIEWSYSTEMTABLE, polling the supported view instead.
func setupSupportedStatementStats(
	ctx context.Context, t *testing.T, admin, ro database.Connection,
) {
	t.Helper()
	persistStatement(ctx, t, admin, ro, "information_schema.crdb_statement_statistics")
}

// persistStatement runs a query and polls statsTable until it's flushed.
//
// The wait is for a non-internal fingerprint in the newest aggregation
// bucket, which is what the collections select on. Waiting for the table's
// row count to grow instead lets a flush batch of internal statements
// satisfy the poll while the test's own statement is still pending, leaving
// the collection with nothing to report.
func persistStatement(
	ctx context.Context, t *testing.T, admin, ro database.Connection, statsTable string,
) {
	t.Helper()
	r := require.New(t)

	lowerStatsFlushInterval(ctx, t, admin)

	_, err := admin.Exec(ctx, "CREATE TABLE p (id INT PRIMARY KEY, v STRING)")
	r.NoError(err)
	_, err = admin.Exec(ctx, "INSERT INTO p VALUES (1, 'a')")
	r.NoError(err)
	_, err = admin.Exec(ctx, "SELECT v FROM p WHERE id = 1")
	r.NoError(err)

	r.True(pollUntil(20*time.Second, 500*time.Millisecond, func() bool {
		var n int
		err := ro.QueryRow(ctx,
			"SELECT count(*) FROM "+statsTable+" "+
				"WHERE app_name NOT LIKE '$ internal-%' "+
				"AND aggregated_ts = (SELECT max(aggregated_ts) FROM "+statsTable+")").
			Scan(&n)
		return err == nil && n > 0
	}), "expected a non-internal fingerprint in the newest persisted aggregation bucket")
}

// lowerStatsFlushInterval shortens sql.stats.flush.interval once per run.
func lowerStatsFlushInterval(ctx context.Context, t *testing.T, admin database.Connection) {
	t.Helper()
	statsFlushOnce.Do(func() {
		_, err := admin.Exec(ctx, "SET CLUSTER SETTING sql.stats.flush.interval = '2s'")
		require.NoError(t, err)
	})
}

// setupPlanChange runs the same statement before and after adding an index,
// so its fingerprint has two plans in the persisted statistics, which
// stmt_plans.yaml requires.
func setupPlanChange(ctx context.Context, t *testing.T, admin, ro database.Connection) {
	t.Helper()
	r := require.New(t)

	lowerStatsFlushInterval(ctx, t, admin)

	_, err := admin.Exec(ctx, "CREATE TABLE pc (id INT PRIMARY KEY, v INT)")
	r.NoError(err)
	_, err = admin.Exec(ctx, "INSERT INTO pc SELECT i, i % 10 FROM generate_series(1, 100) AS i")
	r.NoError(err)
	_, err = admin.Exec(ctx, "SELECT id FROM pc WHERE v = 5")
	r.NoError(err)
	_, err = admin.Exec(ctx, "CREATE INDEX ON pc (v)")
	r.NoError(err)
	_, err = admin.Exec(ctx, "SELECT id FROM pc WHERE v = 5")
	r.NoError(err)

	r.True(pollUntil(20*time.Second, 500*time.Millisecond, func() bool {
		var n int
		err := ro.QueryRow(ctx,
			"SELECT count(*) FROM (SELECT fingerprint_id FROM system.statement_statistics "+
				"WHERE aggregated_ts >= date_trunc('hour', now()) - INTERVAL '1 hour' "+
				"AND app_name NOT LIKE '$%' "+
				"GROUP BY fingerprint_id, app_name HAVING count(DISTINCT plan_hash) > 1)").Scan(&n)
		return err == nil && n > 0
	}), "expected a fingerprint with two persisted plans")
}

// setupActiveSession keeps a statement running until active session history
// has sampled it, which the ash_*.yaml collections read.
func setupActiveSession(ctx context.Context, t *testing.T, admin, ro database.Connection) {
	t.Helper()
	r := require.New(t)

	ashEnabledOnce.Do(func() {
		_, err := admin.Exec(ctx, "SET CLUSTER SETTING obs.ash.enabled = true")
		r.NoError(err)
	})

	go func() {
		_, _ = admin.Exec(ctx, "SELECT pg_sleep(5)")
	}()

	r.True(pollUntil(5*time.Second, 200*time.Millisecond, func() bool {
		var n int
		err := ro.QueryRow(ctx,
			"SELECT count(*) FROM information_schema.crdb_cluster_active_session_history "+
				"WHERE workload_type = 'STATEMENT' AND sample_time > now() - INTERVAL '10 seconds' "+
				"AND coalesce(app_name, '') NOT LIKE '$%'").Scan(&n)
		return err == nil && n > 0
	}), "expected an active session history sample for the test statement")
}
