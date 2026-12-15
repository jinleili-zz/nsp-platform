package saga

import (
	"database/sql"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// All engines and connections in one test share a schema. Independent tests
// and even separate test processes can use the same TEST_DSN concurrently.
var testSchemas sync.Map

func getTestDSN(t *testing.T) string {
	t.Helper()
	if v, ok := testSchemas.Load(t); ok {
		return v.(string)
	}
	dsn := os.Getenv("TEST_DSN")
	if dsn == "" {
		t.Skip("TEST_DSN is required for PostgreSQL tests")
	}
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		var err error
		dsn, err = pq.ParseURL(dsn)
		if err != nil {
			t.Fatal(err)
		}
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := "saga_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = admin.Exec("CREATE SCHEMA " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		testSchemas.Delete(t)
		db, err := sql.Open("postgres", dsn)
		if err != nil {
			t.Error(err)
			return
		}
		defer db.Close()
		if _, err = db.Exec("DROP SCHEMA " + name + " CASCADE"); err != nil {
			t.Error(err)
		}
	})
	scoped := dsn + " search_path=" + name
	db, err := sql.Open("postgres", scoped)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var schema string
	if err = db.QueryRow("SELECT current_schema()").Scan(&schema); err != nil || schema != name {
		t.Fatalf("unexpected schema %q: %v", schema, err)
	}
	migrateTestDB(t, db)
	testSchemas.Store(t, scoped)
	return scoped
}

func migrateTestDB(t *testing.T, db *sql.DB) {
	t.Helper()
	migration, err := os.ReadFile("migrations/saga.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(string(migration)); err != nil {
		t.Fatal(err)
	}
}

func setupTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", getTestDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestMigrationFromPreAuthSchema(t *testing.T) {
	db := setupTestDB(t)
	if _, err := db.Exec("ALTER TABLE saga_steps DROP COLUMN auth_ak"); err != nil {
		t.Fatal(err)
	}
	migrateTestDB(t, db)
	migrateTestDB(t, db)
	if _, err := db.Exec("SELECT auth_ak FROM saga_steps LIMIT 0"); err != nil {
		t.Fatal(err)
	}
}
