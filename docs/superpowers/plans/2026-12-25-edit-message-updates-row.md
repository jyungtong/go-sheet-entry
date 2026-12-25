# Plan: edit a Telegram message to update its sheet row

Spec: `docs/superpowers/specs/2026-12-25-edit-message-updates-row-design.md`

Branch: `feat/edit-message-updates-row`. No new dependencies. For each task, write
the test first, see it fail, add the code, see it pass, then commit.

## Task 1: Save and load message rows

Files: `db/migrations/000002_create_message_row.{up,down}.sql`, `main.go`,
`main_test.go`

- [ ] Add the up migration (table from the spec) and the down migration
  (`DROP TABLE message_row;`).
- [ ] Test: with a temporary SQLite file and `runMigrations`, save a row, load it,
  save it again with new values, and load the new values. An unknown message
  returns `sql.ErrNoRows`.
- [ ] Add to `main.go`:

```go
type messageRow struct {
	SpreadsheetID string
	Range         string
	Values        []interface{}
}

func saveMessageRow(db *sql.DB, chatID int64, messageID int, row messageRow) error {
	values, err := json.Marshal(row.Values)
	if err != nil {
		return err
	}
	_, err = db.Exec(`
		INSERT INTO message_row(chat_id, message_id, spreadsheet_id, row_range, row_values)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(chat_id, message_id) DO UPDATE SET
			spreadsheet_id = excluded.spreadsheet_id,
			row_range = excluded.row_range,
			row_values = excluded.row_values
	`, chatID, messageID, row.SpreadsheetID, row.Range, string(values))
	return err
}

func getMessageRow(db *sql.DB, chatID int64, messageID int) (messageRow, error) {
	var row messageRow
	var values string
	err := db.QueryRow(`
		SELECT spreadsheet_id, row_range, row_values
		FROM message_row
		WHERE chat_id = ? AND message_id = ?
	`, chatID, messageID).Scan(&row.SpreadsheetID, &row.Range, &values)
	if err != nil {
		return messageRow{}, err
	}
	err = json.Unmarshal([]byte(values), &row.Values)
	return row, err
}
```

- [ ] Commit: `feat: store the sheet row of each message`

## Task 2: Insert a row and remember it

Files: `main.go`, `main_test.go`

- [ ] Add a fake Sheets server to the tests with `httptest`. It holds one row per
  spreadsheet ID, counts writes, and handles:
  - `POST .../values/{range}:append`: store the row, return range `Sheet1!A5:D5`
    (last column depends on width) and the values
  - `GET .../values/{range}`: return the row without empty cells at the end
  - `PUT .../values/{range}`: skip `null` cells, store the rest, return the values

  Create the client with `option.WithEndpoint(srv.URL + "/")` and
  `option.WithHTTPClient(srv.Client())`.
- [ ] Test: `insertRow` appends today's date plus the values, and saves the
  spreadsheet ID, range and values.
- [ ] Test: if the record can't be saved (closed database), `insertRow` returns
  `errRowNotSaved` and the row is still in the sheet.
- [ ] Add to `main.go`:

```go
var (
	errRowNotSaved = errors.New("sheet written but message row not saved")
	errRowChanged  = errors.New("sheet row was moved or changed")
)

func parseEntry(text string) []interface{} {
	var entry []interface{}
	for _, v := range strings.Split(text, ",") {
		entry = append(entry, strings.TrimSpace(v))
	}
	return entry
}

// padRow adds empty cells until the row has at least width cells.
func padRow(row []interface{}, width int) []interface{} {
	padded := append([]interface{}{}, row...)
	for len(padded) < width {
		padded = append(padded, "")
	}
	return padded
}

// rememberRow saves what Google says it wrote, so a later edit can check it.
func rememberRow(db *sql.DB, chatID int64, messageID int, row messageRow, written *sheets.ValueRange, width int) error {
	if written == nil || len(written.Values) == 0 {
		return fmt.Errorf("%w: no values in response", errRowNotSaved)
	}
	row.Values = padRow(written.Values[0], width)
	if err := saveMessageRow(db, chatID, messageID, row); err != nil {
		return fmt.Errorf("%w: %v", errRowNotSaved, err)
	}
	return nil
}

func insertRow(ctx context.Context, db *sql.DB, svc *sheets.Service, spreadsheetID, sheetRange string, chatID int64, messageID int, entry []interface{}) error {
	values := append([]interface{}{time.Now().Format(time.DateOnly)}, entry...)
	res, err := svc.Spreadsheets.Values.
		Append(spreadsheetID, sheetRange, &sheets.ValueRange{Values: [][]interface{}{values}}).
		ValueInputOption("USER_ENTERED").
		IncludeValuesInResponse(true).
		ResponseValueRenderOption("FORMULA").
		Context(ctx).
		Do()
	if err != nil {
		return err
	}
	if res.Updates == nil {
		return fmt.Errorf("%w: no update details in response", errRowNotSaved)
	}
	row := messageRow{SpreadsheetID: spreadsheetID, Range: res.Updates.UpdatedRange}
	return rememberRow(db, chatID, messageID, row, res.Updates.UpdatedData, len(values))
}
```

- [ ] Commit: `feat: remember the row when inserting`

## Task 3: Update a row

Files: `main.go`, `main_test.go`

- [ ] Test `rowStart`: `Sheet1!A5:D5` gives `Sheet1!A5` and `Sheet1!A5:5`;
  `'My: sheet!'!AB12:AD12` gives `'My: sheet!'!AB12` and `'My: sheet!'!AB12:12`.
- [ ] Test `updateRow`:
  - normal edit: values change, date stays
  - second edit of the same message works
  - fewer values: leftover cell is empty, and a further edit still works
  - more values: extra cell is filled
  - more values with content in the extra cell: `errRowChanged`, no write
  - row changed in the sheet: `errRowChanged`, no write
  - row deleted, nothing at that position: `errRowChanged`, no write
  - unknown message: `sql.ErrNoRows`, no write
  - two spreadsheets: only the original one changes
- [ ] Add to `main.go`:

```go
// rowStart turns "Sheet1!A5:D5" into its start cell "Sheet1!A5" and
// "Sheet1!A5:5", which means from that cell to the end of the row.
func rowStart(rowRange string) (start string, toEnd string) {
	i := strings.LastIndex(rowRange, "!") + 1
	cell, _, _ := strings.Cut(rowRange[i:], ":")
	rowNumber := strings.TrimLeft(cell, "ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	start = rowRange[:i] + cell
	return start, start + ":" + rowNumber
}

func updateRow(ctx context.Context, db *sql.DB, svc *sheets.Service, chatID int64, messageID int, entry []interface{}) error {
	row, err := getMessageRow(db, chatID, messageID)
	if err != nil {
		return err
	}

	start, toEnd := rowStart(row.Range)
	res, err := svc.Spreadsheets.Values.
		Get(row.SpreadsheetID, toEnd).
		ValueRenderOption("FORMULA").
		Context(ctx).
		Do()
	if err != nil {
		return err
	}
	var current []interface{}
	if len(res.Values) > 0 {
		current = res.Values[0]
	}

	values := append([]interface{}{nil}, entry...) // nil keeps the date cell
	width := max(len(values), len(row.Values))
	// Padding the saved row also requires any extra cells to be empty.
	if !reflect.DeepEqual(padRow(current, width)[:width], padRow(row.Values, width)) {
		return errRowChanged
	}

	updated, err := svc.Spreadsheets.Values.
		Update(row.SpreadsheetID, start, &sheets.ValueRange{Values: [][]interface{}{padRow(values, width)}}).
		ValueInputOption("USER_ENTERED").
		IncludeValuesInResponse(true).
		ResponseValueRenderOption("FORMULA").
		Context(ctx).
		Do()
	if err != nil {
		return err
	}
	return rememberRow(db, chatID, messageID, row, updated.UpdatedData, width)
}
```

- [ ] Commit: `feat: update a saved row safely`

## Task 4: Connect the bot

File: `main.go`

- [ ] Set `Synchronous: true` in `tele.Settings`.
- [ ] Add the shared service setup:

```go
const sheetTimeout = 30 * time.Second

func newSheetService(ctx context.Context, refreshToken string) (*sheets.Service, error) {
	token := &oauth2.Token{RefreshToken: refreshToken}
	return sheets.NewService(ctx, option.WithTokenSource(oauthConfig.TokenSource(ctx, token)))
}
```

- [ ] Change `OnText` to use `newSheetService`, `parseEntry` and `insertRow`, with
  a `sheetTimeout` context. Keep today's replies, and add the reply for
  `errRowNotSaved`.
- [ ] Add the edit handler:

```go
b.Handle(tele.OnEdited, func(c tele.Context) error {
	msg := c.Message()
	if msg.Text == "" || strings.HasPrefix(msg.Text, "/") {
		return nil
	}

	refreshToken, _, _, err := getUserGSheet(db, c.Sender().ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Println("getUserGSheet error:", err)
		return c.Send("failed to update row")
	}
	if refreshToken == "" {
		return c.Send("not authenticated")
	}

	ctx, cancel := context.WithTimeout(context.Background(), sheetTimeout)
	defer cancel()

	svc, err := newSheetService(ctx, refreshToken)
	if err != nil {
		log.Println("error initializing sheet service:", err)
		return c.Send("failed to update row")
	}

	err = updateRow(ctx, db, svc, msg.Chat.ID, msg.ID, parseEntry(msg.Text))
	switch {
	case err == nil:
		return c.Send("Row updated!")
	case errors.Is(err, sql.ErrNoRows):
		return c.Send("Can't find the row for this message")
	case errors.Is(err, errRowChanged):
		return c.Send("Row was moved or changed, please edit the sheet directly")
	case errors.Is(err, errRowNotSaved):
		log.Println("failed to save message row:", err)
		return c.Send("Row updated, but further edits to this message won't work")
	default:
		log.Println("failed to update row:", err)
		return c.Send("failed to update row")
	}
})
```

- [ ] Commit: `feat: update the sheet row when a message is edited`

## Task 5: Final checks

- [ ] Run `gofmt -l .`, `go vet ./...`, `go test ./...`, and the arm64 build command
  from `.github/workflows/ci.yml`.
- [ ] Review the full diff against the spec.
- [ ] Manual check with a real bot and a test sheet (needs the user's credentials):
  1. Send `mcd, 10, foot`, then edit it to `mcd, 10, food`. The same row changes and
     the date stays.
  2. Edit it again to `mcd, 12`. The third value is cleared.
  3. Edit it again to `mcd, 12, food, lunch`. The new cell is filled.
  4. Delete a row above it, then edit again. The bot refuses and changes nothing.

  Steps 2 and 3 matter most. They confirm that Google returns the full row,
  including the skipped date cell, after an update. The fake server assumes this.
