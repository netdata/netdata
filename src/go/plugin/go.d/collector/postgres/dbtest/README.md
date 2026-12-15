# DB-backed tests of the postgres collector

Most postgres collector tests run against SQL mocks. The tests in `*_integration_test.go` (and a few others) need real
PostgreSQL servers and skip unless environment variables name them. `run.sh` starts those servers in throwaway Docker
containers, runs the whole test package against each, and removes the containers.

## Run it

From the repository root:

```bash
src/go/plugin/go.d/collector/postgres/dbtest/run.sh
```

What a run does:

- Builds the package's test binary once (`go test -c`).
- For each `pg_stat_statements.max` setting (default `500` and `5000`):
  - starts a Percona Server for PostgreSQL 17 with `pg_stat_monitor` and `pg_stat_statements` preloaded;
  - for each PostgreSQL major version (default 12 to 17), starts the official `postgres:<version>` image with
    `pg_stat_statements` preloaded, runs every test of the package against it and the Percona server, and removes it.
- Removes every container it started, with its data volume, when it ends, fails or is interrupted.
- Writes the test output of each run (`pg<version>-max<max>.log`) and `summary.txt` to a new temporary directory, or
  to `DIR` with `-o DIR`, prints the directory at the end, and exits non-zero when any run failed.

A full run takes a few minutes; only one PostgreSQL server runs beside the Percona server at a time.

Options:

| Option | Effect |
|---|---|
| `VERSION...` | Test only these major versions, for example `run.sh 12 17`. |
| `-m MAX` | Use this `pg_stat_statements.max`; repeat for several passes. |
| `-r REGEX` | Run only the matching tests (`go test -run`), for example `-r 'QueryPlan'`. |
| `-o DIR` | Put the test binary and logs in `DIR`. |
| `-R` | Build the tests with the race detector. |

## Requirements

- Docker and Go.
- The images, already pulled: `run.sh` starts containers with `--pull never` and lists the `docker pull` commands
  for any image that is missing:
  - `postgres:12` to `postgres:17` (the versions you test);
  - `percona/percona-distribution-postgresql:17`.

## What the tests receive

`run.sh` publishes each server on a random `127.0.0.1` port, generates one password per run, and redacts it in the
commands it prints. The test binary gets:

| Variable | Value | Enables |
|---|---|---|
| `NETDATA_POSTGRES_TEST_DSN` | superuser DSN of the `postgres:<version>` server | the DB-backed tests |
| `NETDATA_POSTGRES_PGSM_TEST_DSN` | superuser DSN of the Percona server | the `pg_stat_monitor` tests |
| `NETDATA_POSTGRES_PASSFILE_TEST_PASSWORD`, `PGHOST`, `PGPORT`, `PGUSER` | the superuser login of the `postgres:<version>` server, which has `metrics` and `shop` databases | `TestSecondaryDatabasePassfilePostgreSQL` |

Other variables in your environment reach the tests unchanged. `NETDATA_POSTGRES_QUERY_PLAN_DIR=<dir>` makes
`TestRelationSelectionPostgreSQL` write the plans of the relation queries to `<dir>`.

The tests create their own roles, databases and tables, and reset the statistics they read: always point these
variables at isolated servers, never at a server with data you need.

## Check plans on Aurora PostgreSQL

Use an isolated Aurora writer with `pg_stat_statements` in the job database. Connect with a monitoring login
that has `pg_monitor` and `sslmode=verify-full` with the RDS CA. The Docker suite needs a PostgreSQL superuser.
On Aurora, exercise the collector's Functions directly. If the test admin cannot create a schema owned by
the test login, create it as the admin and grant that login `USAGE` and `CREATE` on the test schema.

1. Run a recognizable read as the monitoring login. Open it from Top Queries and request the estimated generic
   plan. Check that Query Plan also works without a statement ID when the ranking includes `rdsadmin` queries.
2. Check a read from a database where the login lacks `CONNECT`. Its generic plan must be unavailable. A recorded
   plan, if present, must still open. Leave the database permissions unchanged.
3. With `aurora_compute_plan_id` on, run the read again. Verify that `pg_catalog.aurora_stat_plans(false)` has
   an `estimate` or `actual` entry for the same database, user, query ID and top-level flag. A scan of `pg_proc`
   can omit this function even when the qualified signature resolves. Check that Query Plan selects the recorded
   plan automatically.
4. With Plan History enabled, keep the read among the charted statements and repeat it after the first capture.
   Aurora uses the first capture as a baseline. Check the next event for `PGPLAN_SOURCE=aurora` and open its
   Query Plan link. If the ranking also includes an inaccessible database, verify that it does not prevent
   capture of the test statement.

## Add a DB-backed test

- Read the DSN with `testDSN(t, testDSNEnv)` (or `"NETDATA_POSTGRES_PGSM_TEST_DSN"` for `pg_stat_monitor`), so the
  test skips without a server.
- Skip with a reason when the test needs a PostgreSQL version or extension version the server lacks.
- Clean up the roles and databases you create (`testCluster.createLogin`, `testCluster.createDatabase`).
- A test that needs another server setting or fixture also needs it in `run.sh`.
