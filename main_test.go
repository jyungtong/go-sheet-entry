package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/option"
	sheets "google.golang.org/api/sheets/v4"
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

// fakeSheets is a small Google Sheets server. Each spreadsheet has one row,
// which starts at Sheet1!A5.
type fakeSheets struct {
	rows       map[string][]interface{}
	writes     int
	failWrites bool
	renders    []string // render option of each request
	requests   []string // method, spreadsheet, range and input option
}

func newFakeSheets(t *testing.T) (*fakeSheets, *sheets.Service) {
	t.Helper()
	fake := &fakeSheets{rows: map[string][]interface{}{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	svc, err := sheets.NewService(t.Context(),
		option.WithEndpoint(srv.URL+"/"), option.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return fake, svc
}

func (f *fakeSheets) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v4/spreadsheets/")
	id, cellRange, _ := strings.Cut(path, "/values/")
	query := r.URL.Query()
	w.Header().Set("Content-Type", "application/json")
	f.requests = append(f.requests, strings.TrimSpace(
		fmt.Sprintf("%s %s %s %s", r.Method, id, cellRange, query.Get("valueInputOption"))))

	if r.Method == http.MethodGet {
		f.renders = append(f.renders, query.Get("valueRenderOption"))
		row := f.rows[id]
		for len(row) > 0 && row[len(row)-1] == "" { // Google drops empty cells at the end
			row = row[:len(row)-1]
		}
		res := map[string]interface{}{"range": cellRange}
		if len(row) > 0 {
			res["values"] = [][]interface{}{row}
		}
		json.NewEncoder(w).Encode(res)
		return
	}

	f.renders = append(f.renders, query.Get("responseValueRenderOption"))
	f.writes++
	if f.failWrites {
		http.Error(w, `{"error":{"code":403,"message":"denied"}}`, http.StatusForbidden)
		return
	}
	var body struct{ Values [][]interface{} }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Values) != 1 {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}

	isAppend := strings.HasSuffix(cellRange, ":append")
	var row []interface{}
	if !isAppend {
		row = append(row, f.rows[id]...)
	}
	for i, v := range body.Values[0] {
		if i >= len(row) {
			row = append(row, "")
		}
		if v == nil { // null leaves the cell alone
			continue
		}
		if s, ok := v.(string); ok { // USER_ENTERED turns "10" into a number
			if n, err := strconv.ParseFloat(s, 64); err == nil {
				v = n
			}
		}
		row[i] = v
	}
	f.rows[id] = row

	updates := map[string]interface{}{
		"updatedRange": fmt.Sprintf("Sheet1!A5:%c5", 'A'+len(row)-1),
		"updatedData":  map[string]interface{}{"values": [][]interface{}{row}},
	}
	if isAppend {
		json.NewEncoder(w).Encode(map[string]interface{}{"updates": updates})
		return
	}
	json.NewEncoder(w).Encode(updates)
}

func TestInsertRow(t *testing.T) {
	db := newTestDB(t)
	fake, svc := newFakeSheets(t)
	err := insertRow(t.Context(), db, svc, "sheet-a", "Sheet1!A:D", 1, 2, parseEntry("mcd, 10, foot"))
	if err != nil {
		t.Fatal(err)
	}
	want := []interface{}{time.Now().Format(time.DateOnly), "mcd", 10.0, "foot"}
	if !reflect.DeepEqual(fake.rows["sheet-a"], want) {
		t.Fatalf("sheet row %v, want %v", fake.rows["sheet-a"], want)
	}
	wantRequests := []string{"POST sheet-a Sheet1!A:D:append USER_ENTERED"}
	if !reflect.DeepEqual(fake.requests, wantRequests) {
		t.Fatalf("requests %q, want %q", fake.requests, wantRequests)
	}
	got, err := getMessageRow(db, 1, 2)
	if err != nil || !reflect.DeepEqual(got, messageRow{"sheet-a", "Sheet1!A5:D5", want}) {
		t.Fatalf("saved %v, %v", got, err)
	}
}

func TestInsertRowNotSaved(t *testing.T) {
	db := newTestDB(t)
	fake, svc := newFakeSheets(t)
	db.Close()
	err := insertRow(t.Context(), db, svc, "sheet-a", "Sheet1!A:D", 1, 2, parseEntry("mcd, 10, foot"))
	if !errors.Is(err, errRowNotSaved) || fake.writes != 1 {
		t.Fatalf("got %v with %d writes, want errRowNotSaved with 1", err, fake.writes)
	}
}

func TestRowStart(t *testing.T) {
	for in, want := range map[string][2]string{
		"Sheet1!A5:D5":           {"Sheet1!A5", "Sheet1!A5:5"},
		"Sheet1!B5:E5":           {"Sheet1!B5", "Sheet1!B5:5"},
		"'My: sheet!'!AB12:AD12": {"'My: sheet!'!AB12", "'My: sheet!'!AB12:12"},
	} {
		start, toEnd := rowStart(in)
		if start != want[0] || toEnd != want[1] {
			t.Errorf("rowStart(%q) = %q, %q", in, start, toEnd)
		}
	}
}

const testDate = "2026-12-01" // not today, so a changed date is noticed

// seed puts a row in sheet-a and saves it as message 2 in chat 1.
func seed(t *testing.T, db *sql.DB, fake *fakeSheets, cells ...interface{}) {
	t.Helper()
	row := append([]interface{}{testDate}, cells...)
	fake.rows["sheet-a"] = row
	if err := saveMessageRow(db, 1, 2, messageRow{"sheet-a", "Sheet1!A5:D5", row}); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateRow(t *testing.T) {
	db := newTestDB(t)
	fake, svc := newFakeSheets(t)
	seed(t, db, fake, "mcd", 10.0, "foot")

	// Edits run one after another on the same message.
	for _, step := range []struct {
		text string
		want []interface{}
	}{
		{"mcd, 10, food", []interface{}{testDate, "mcd", 10.0, "food"}},
		{"mcd, 12", []interface{}{testDate, "mcd", 12.0, ""}},
		{"mcd, 12, food, lunch", []interface{}{testDate, "mcd", 12.0, "food", "lunch"}},
	} {
		fake.requests = nil
		if err := updateRow(t.Context(), db, svc, 1, 2, parseEntry(step.text)); err != nil {
			t.Fatalf("%q: %v", step.text, err)
		}
		wantRequests := []string{"GET sheet-a Sheet1!A5:5", "PUT sheet-a Sheet1!A5 USER_ENTERED"}
		if !reflect.DeepEqual(fake.requests, wantRequests) {
			t.Fatalf("%q: requests %q, want %q", step.text, fake.requests, wantRequests)
		}
		if !reflect.DeepEqual(fake.rows["sheet-a"], step.want) {
			t.Fatalf("%q: row %v, want %v", step.text, fake.rows["sheet-a"], step.want)
		}
	}
}

func TestUpdateRowTrailingEmpty(t *testing.T) {
	db := newTestDB(t)
	fake, svc := newFakeSheets(t)
	seed(t, db, fake, "mcd", 10.0, "")
	if err := updateRow(t.Context(), db, svc, 1, 2, parseEntry("mcd, 10, food")); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateRowRefused(t *testing.T) {
	for name, row := range map[string][]interface{}{
		"value changed":      {testDate, "kfc", 10.0, "foot"},
		"row gone":           nil,
		"extra cell is used": {testDate, "mcd", 10.0, "foot", "my note"},
	} {
		t.Run(name, func(t *testing.T) {
			db := newTestDB(t)
			fake, svc := newFakeSheets(t)
			seed(t, db, fake, "mcd", 10.0, "foot")
			fake.rows["sheet-a"] = row
			err := updateRow(t.Context(), db, svc, 1, 2, parseEntry("mcd, 10, food, lunch"))
			if !errors.Is(err, errRowChanged) || fake.writes != 0 {
				t.Fatalf("got %v with %d writes, want errRowChanged with 0", err, fake.writes)
			}
		})
	}
}

func TestUpdateRowUnknownMessage(t *testing.T) {
	fake, svc := newFakeSheets(t)
	err := updateRow(t.Context(), newTestDB(t), svc, 1, 99, parseEntry("mcd, 10, food"))
	if !errors.Is(err, sql.ErrNoRows) || fake.writes != 0 {
		t.Fatalf("got %v with %d writes, want sql.ErrNoRows with 0", err, fake.writes)
	}
}

func TestUpdateRowWriteFails(t *testing.T) {
	db := newTestDB(t)
	fake, svc := newFakeSheets(t)
	seed(t, db, fake, "mcd", 10.0, "foot")
	fake.failWrites = true
	if err := updateRow(t.Context(), db, svc, 1, 2, parseEntry("mcd, 10, food")); err == nil {
		t.Fatal("want an error")
	}
	fake.failWrites = false
	if err := updateRow(t.Context(), db, svc, 1, 2, parseEntry("mcd, 10, food")); err != nil {
		t.Fatalf("retry: %v", err)
	}
}

func TestUpdateRowUsesFormulaText(t *testing.T) {
	db := newTestDB(t)
	fake, svc := newFakeSheets(t)
	seed(t, db, fake, "mcd", "=5+5", "foot")
	if err := updateRow(t.Context(), db, svc, 1, 2, parseEntry("mcd, =5+5, food")); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fake.renders, []string{"FORMULA", "FORMULA"}) { // read, then write
		t.Fatalf("render options %v", fake.renders)
	}
}

func TestIsEntry(t *testing.T) {
	for text, want := range map[string]bool{"": false, "/status": false, "mcd, 10, food": true} {
		if isEntry(text) != want {
			t.Errorf("isEntry(%q) = %v", text, !want)
		}
	}
}

func TestEditReply(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, "Row updated!"},
		{sql.ErrNoRows, "Can't find the row for this message"},
		{errRowChanged, "Row was moved or changed, please edit the sheet directly"},
		{fmt.Errorf("wrapped: %w", errRowNotSaved), "Row updated, but further edits to this message won't work"},
		{errors.New("boom"), "failed to update row"},
	} {
		if got := editReply(tc.err); got != tc.want {
			t.Errorf("editReply(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestGetUserGSheetWithoutSheet(t *testing.T) {
	db := newTestDB(t)
	// This is what /token saves before /use_sheet is run.
	if _, err := db.Exec(`INSERT INTO user_gsheet(user_id, refresh_token) VALUES (1, 'token')`); err != nil {
		t.Fatal(err)
	}
	token, sheetURL, sheetName, err := getUserGSheet(db, 1)
	if err != nil || token != "token" || sheetURL != "" || sheetName != "" {
		t.Fatalf("got %q, %q, %q, %v", token, sheetURL, sheetName, err)
	}
}
