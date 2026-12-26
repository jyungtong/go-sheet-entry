# Edit a Telegram message to update its sheet row

Date: 2026-12-25
Status: approved

## Goal

When a user edits a message that created a row, the bot updates that same row.

Example:

1. User sends `mcd, 10, foot`. The bot adds `2026-12-25 | mcd | 10 | foot`.
2. User edits the message to `mcd, 10, food`.
3. The same row becomes `2026-12-25 | mcd | 10 | food`. No new row is added.

## Current state

- All code is in `main.go`. The `tele.OnText` handler appends a row.
- Nothing links a message to its row.
- Edited messages are ignored, because there is no `tele.OnEdited` handler.

## Behaviour

| Case | Sheet | Reply |
|---|---|---|
| Row found and unchanged | Row updated, date kept | `Row updated!` |
| Fewer values than before | Leftover cells cleared | `Row updated!` |
| More values, extra cells empty | Extra cells filled | `Row updated!` |
| More values, an extra cell has content | No change | `Row was moved or changed, please edit the sheet directly` |
| Row differs from what the bot last wrote | No change | `Row was moved or changed, please edit the sheet directly` |
| No saved row (old message or failed insert) | No change | `Can't find the row for this message` |
| User has no Google token | No change | `not authenticated` |
| Google or database read fails | No change | `failed to update row` |
| New text is empty or starts with `/` | No change | No reply |

An edit always goes to the spreadsheet the row was created in, even if the user
has run `/use_sheet` since then.

## Approaches considered

1. **Save the row position in SQLite and check the row before writing (chosen).**
   Small and safe. It refuses the edit if the row moved.
2. **Save the position without a check.** Less code, but after a row is deleted
   or sorted, an edit could silently overwrite another entry.
3. **Tag rows with Google Sheets developer metadata.** Could follow some moved
   rows, but needs extra API calls and more code. Not worth it for now.

## Design

### Database

New migration `000002_create_message_row`, up and down:

```sql
CREATE TABLE message_row (
  chat_id INTEGER NOT NULL,
  message_id INTEGER NOT NULL,
  spreadsheet_id TEXT NOT NULL,
  row_range TEXT NOT NULL,
  row_values TEXT NOT NULL,
  PRIMARY KEY (chat_id, message_id)
);
```

- `row_range` is the range Google returns, for example `Sheet1!A5:D5`.
- `row_values` is a JSON array of the values Google returns after the write. It is
  padded with `""` to the full written width, because Google may drop empty cells
  at the end.

### Insert

The append request also asks Google to return the written values. After it
succeeds, the bot saves a `message_row` record.

If the row is inserted but the record can't be saved, the bot logs the error and
replies `Row inserted, but editing this message won't update it`.

### Edit

1. Load the record by chat ID and message ID.
2. Read the sheet row from the saved start cell to the end of the row, for
   example `Sheet1!A5:5`.
3. Compare it with `row_values`. Any extra cells the new text needs must be empty.
   If either check fails, stop.
4. Write from the start cell. The date is sent as `null`, which tells Google to
   leave that cell alone. Leftover cells are sent as `""`, which clears them.
5. Save the new values, so the message can be edited again. The start cell never
   changes, so `row_range` stays as it was.

If step 5 fails, the bot logs the error and replies
`Row updated, but further edits to this message won't work`.

### Details

- All reads and returned values use the `FORMULA` render option. A formula is
  compared as its text, so a changing result does not block an edit. Cell
  formatting changes don't matter either.
- Writes keep using `USER_ENTERED`, as inserts do today.
- The bot is set to `Synchronous: true`, so updates are handled in order. Without
  it, a quick edit could run before its insert is saved, or two edits could finish
  in the wrong order. The cost is that one slow request delays the next.
- Each Google operation gets a 30-second timeout, so a stuck call can't block
  the bot forever.

### Code structure

Everything stays in `main.go`. Shared steps move out of the `OnText` handler into
small functions: parse the text, create the Sheets service, insert a row, and
update a row. Insert and update take the database and Sheets service as
arguments, so tests can pass in a fake server.

## Tests

`main_test.go` uses a temporary SQLite database and a fake HTTP Sheets server:

- a normal edit keeps the date and updates the same row
- a second edit of the same message works
- fewer values clear the leftover cells
- more values fill empty cells, and are refused if a cell has content
- a moved or changed row is refused, with no write request sent
- an unknown message is refused, with no write request sent
- an edit goes to the original spreadsheet

One manual check with a real bot and sheet confirms the real Google behaviour.

## Known limits

- After rows are deleted, inserted or sorted, edits to messages whose rows moved
  are refused.
- If an identical row (same date and values) now sits at the saved position, the
  bot can't tell them apart and updates that one.
- A manual change made between the check and the write can be overwritten.
- Messages sent before this feature can't be edited through the bot.
- If Google saves an edit but its reply times out, the bot says
  `failed to update row` although the sheet changed. Later edits to that message
  are then refused as moved or changed.

## Out of scope

- Deleting a row when its message is deleted. Telegram does not tell bots about
  normal chat deletions.
- Changing the date through an edit.
- Cleaning up old `message_row` records.
- Encrypting `data.db`. It already holds Google refresh tokens as plain text, and
  will now also hold entry values. This should be handled separately.
