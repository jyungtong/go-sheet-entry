package main

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
)

func newTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	runMigrations(db)
	return db
}

func TestMessageRowStorage(t *testing.T) {
	db := newTestDB(t)
	_, err := getMessageRow(db, 1, 2)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("got %v, want sql.ErrNoRows", err)
	}
	for _, item := range []string{"foot", "food"} { // the second save replaces the first
		want := messageRow{"sheet-a", "Sheet1!A5:D5", []interface{}{46381.0, "mcd", 10.0, item}}
		if err := saveMessageRow(db, 1, 2, want); err != nil {
			t.Fatal(err)
		}
		got, err := getMessageRow(db, 1, 2)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, %v, want %v", got, err, want)
		}
	}
}
