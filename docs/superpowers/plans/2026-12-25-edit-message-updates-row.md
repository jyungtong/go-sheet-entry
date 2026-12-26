# Edit Message Updates Row Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Editing a Telegram message updates the Google Sheets row that message created.

**Architecture:** Each insert saves the row position and written values in SQLite. An edit loads that record, checks the row still holds those values, then overwrites it. Insert and update are plain functions that take the database and Sheets client, so tests use a fake HTTP server.

**Tech Stack:** Go 1.26.3, telebot v4, Google Sheets API v4, SQLite (modernc), golang-migrate

**Spec:** `docs/superpowers/specs/2026-12-25-edit-message-updates-row-design.md`

## Global Constraints

- No new dependencies. Production code stays in `main.go`, tests in `main_test.go`.
- Google writes use `USER_ENTERED`. Reads and returned values use `FORMULA`.
- Each Google operation runs under a 30-second timeout context.
- The bot runs with `Synchronous: true`.
- Existing replies stay the same, including `Row inserted!`.
- Never log message text, entry values or tokens.
- End each commit message with `Co-Authored-By: Claude Opus 5.6 <noreply@anthropic.com>`.

## Review Focus

1. Google turns `10` into a number: an edit must still match the saved row (Task 3, `TestUpdateRow`).
2. Entry ends with an empty value, like `mcd, 10,`: Google drops the empty cell when read, and the edit must still work (Task 3, `TestUpdateRowTrailingEmpty`).
3. Table does not start at column A: the edit must write from the table's first column (Task 3, `TestRowStart`).
4. Google rejects the write: the saved record must stay as it was, so a retry works (Task 3, `TestUpdateRowWriteFails`).
5. A cell holds a formula: it is compared as formula text, so a changing result doesn't block edits (Task 3, `TestUpdateRowUsesFormulaText`).

---

### Task 1: Store message rows

**Files:**
- Create: `db/migrations/000002_create_message_row.up.sql`, `db/migrations/000002_create_message_row.down.sql`
- Modify: `main.go`
- Test: `main_test.go`

**Interfaces:**
- Consumes: `runMigrations(db *sql.DB)`
- Produces:
  - `type messageRow struct { SpreadsheetID, Range string; Values []interface{} }`
  - `saveMessageRow(db *sql.DB, chatID int64, messageID int, row messageRow) error`
  - `getMessageRow(db *sql.DB, chatID int64, messageID int) (messageRow, error)`
  - test helper `newTestDB(t *testing.T) *sql.DB`: migrated SQLite file in `t.TempDir()`, closed on cleanup

- [ ] **Step 1: Write `newTestDB` and the failing test**

```go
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
```

- [ ] **Step 2: Run it.** `go test ./... -run TestMessageRowStorage` Expected: build fails, `undefined: getMessageRow`
- [ ] **Step 3: Add the migrations.** Up: the `CREATE TABLE message_row` statement from the spec. Down: `DROP TABLE message_row;`
- [ ] **Step 4: Implement `messageRow`, `saveMessageRow` and `getMessageRow`.** Store `Values` as JSON. Save is an upsert on `(chat_id, message_id)`. Return `sql.ErrNoRows` unwrapped or wrapped with `%w`.
- [ ] **Step 5: Run it again.** Expected: PASS
- [ ] **Step 6: Commit.** `feat: store the sheet row of each message`

### Task 2: Remember the row on insert

**Files:**
- Modify: `main.go`
- Test: `main_test.go`

**Interfaces:**
- Consumes: Task 1
- Produces:
  - `var errRowNotSaved error`: sheet was written, but the record was not saved
  - `parseEntry(text string) []interface{}`: split on `,`, trim spaces
  - `padRow(row []interface{}, width int) []interface{}`: a copy with `""` added up to `width`; never shortens
  - `newSheetService(ctx context.Context, refreshToken string) (*sheets.Service, error)`
  - `insertRow(ctx context.Context, db *sql.DB, svc *sheets.Service, spreadsheetID, sheetRange string, chatID int64, messageID int, entry []interface{}) error`
  - `const sheetTimeout = 30 * time.Second`
  - test helper `newFakeSheets(t *testing.T) (*fakeSheets, *sheets.Service)`, with `type fakeSheets struct { rows map[string][]interface{}; writes int; failWrites bool; renders []string }`

- [ ] **Step 1: Write the fake server** with `httptest`. Connect the client with `option.WithEndpoint(srv.URL + "/")` and `option.WithHTTPClient(srv.Client())`. `rows` maps spreadsheet ID to its single row, at `Sheet1!A5`.
  - `POST …:append` stores the row and returns `updates` with `updatedRange` (`Sheet1!A5:D5` for 4 cells) and `updatedData`.
  - `GET` returns the row without empty cells at the end, or no `values` if the row is empty.
  - `PUT` skips `null` cells, stores the rest, and returns `updatedData`.
  - `POST` and `PUT` turn numeric strings into numbers and add 1 to `writes`. With `failWrites` they return 403 and store nothing.
  - Every request appends its `valueRenderOption` or `responseValueRenderOption` to `renders`.

- [ ] **Step 2: Write the failing tests**

```go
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
```

- [ ] **Step 3: Run them.** `go test ./... -run TestInsertRow` Expected: build fails, `undefined: insertRow`
- [ ] **Step 4: Implement the functions above.** `insertRow` puts today's date first, asks for the written values in the response, pads them to the written width, and saves them. A response without `Updates` or values also returns `errRowNotSaved`.
- [ ] **Step 5: Use them in the `OnText` handler**, with a `sheetTimeout` context. On `errRowNotSaved`, log it and reply `Row inserted, but editing this message won't update it`.
- [ ] **Step 6: Run** `go test ./... && go vet ./...` Expected: PASS, no vet output
- [ ] **Step 7: Commit.** `feat: remember the row when inserting`

### Task 3: Update a saved row

**Files:**
- Modify: `main.go`
- Test: `main_test.go`

**Interfaces:**
- Consumes: Tasks 1 and 2
- Produces:
  - `var errRowChanged error`
  - `rowStart(rowRange string) (start, toEnd string)`
  - `updateRow(ctx context.Context, db *sql.DB, svc *sheets.Service, chatID int64, messageID int, entry []interface{}) error`: returns `sql.ErrNoRows` for an unknown message

- [ ] **Step 1: Write the failing tests**

```go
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
	other := []interface{}{testDate, "kfc", 5.0, "food"}
	fake.rows["sheet-b"] = other

	// Edits run one after another on the same message.
	for _, step := range []struct {
		text string
		want []interface{}
	}{
		{"mcd, 10, food", []interface{}{testDate, "mcd", 10.0, "food"}},
		{"mcd, 12", []interface{}{testDate, "mcd", 12.0, ""}},
		{"mcd, 12, food, lunch", []interface{}{testDate, "mcd", 12.0, "food", "lunch"}},
	} {
		if err := updateRow(t.Context(), db, svc, 1, 2, parseEntry(step.text)); err != nil {
			t.Fatalf("%q: %v", step.text, err)
		}
		if !reflect.DeepEqual(fake.rows["sheet-a"], step.want) {
			t.Fatalf("%q: row %v, want %v", step.text, fake.rows["sheet-a"], step.want)
		}
	}
	if !reflect.DeepEqual(fake.rows["sheet-b"], other) {
		t.Fatal("another spreadsheet changed")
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
```

- [ ] **Step 2: Run them.** `go test ./... -run 'TestRowStart|TestUpdateRow'` Expected: build fails, `undefined: rowStart`
- [ ] **Step 3: Implement `rowStart`.** Split the sheet name at the last `!`, because names may contain `!` or `:`.
- [ ] **Step 4: Implement `updateRow`**, following "Edit" in the spec:
  - Width is the larger of the new row (date plus entry) and the saved row.
  - Read `toEnd`. Pad the current and saved rows to that width and compare that many cells. This also proves the extra cells are empty.
  - Write to `start`, with `nil` for the date and `""` for leftover cells.
  - Save the returned values, padded to the width, and keep `Range`. If saving fails, return `errRowNotSaved`.
- [ ] **Step 5: Run** `go test ./...` Expected: PASS
- [ ] **Step 6: Commit.** `feat: update a saved row safely`

### Task 4: Handle edited messages

**Files:**
- Modify: `main.go` (`initBot`)
- Test: `main_test.go`

**Interfaces:**
- Consumes: Tasks 2 and 3, `getUserGSheet`
- Produces:
  - `isEntry(text string) bool`: false if the text is empty or starts with `/`
  - `editReply(err error) string`

- [ ] **Step 1: Write the failing tests**

```go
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
```

- [ ] **Step 2: Run them.** `go test ./... -run 'TestIsEntry|TestEditReply'` Expected: build fails, `undefined: isEntry`
- [ ] **Step 3: Implement both functions**, and set `Synchronous: true` in `tele.Settings`.
- [ ] **Step 4: Add the `tele.OnEdited` handler.** In this order:
  - Return `nil` if `c.Message().Text` is not an entry. Don't use `c.Text()`, which also returns photo captions.
  - Load the user. `sql.ErrNoRows` or an empty token replies `not authenticated`. Any other error is logged and replies `failed to update row`.
  - Call `updateRow` under a `sheetTimeout` context, with the message's chat ID and message ID.
  - Log any error except `sql.ErrNoRows` and `errRowChanged`, and send `editReply(err)`.
- [ ] **Step 5: Run all checks**

```bash
gofmt -l . && go vet ./... && go test ./...
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o go-sheet-entry-linux-arm64 .
```

Expected: no `gofmt` or `vet` output, tests PASS, build succeeds. The binary is ignored by git.

- [ ] **Step 6: Commit.** `feat: update the sheet row when a message is edited`
- [ ] **Step 7: Manual check, done by the user** with a real bot and a test sheet:
  1. Send `mcd, 10, foot`, then edit it to `mcd, 10, food`. The same row changes and the date stays.
  2. Edit it to `mcd, 12`. The last value is cleared.
  3. Edit it to `mcd, 12, food, lunch`. The new cell is filled.
  4. Delete a row above it and edit again. The bot refuses, and nothing changes.

  Steps 2 and 3 confirm that Google returns the skipped date cell after an update. The fake server assumes this.
