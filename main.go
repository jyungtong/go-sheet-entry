package main

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"net/url"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	tele "gopkg.in/telebot.v4"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"google.golang.org/api/option"
	sheets "google.golang.org/api/sheets/v4"

	_ "modernc.org/sqlite"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/sqlite"
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

//go:embed db/migrations/*.sql
var migrationFS embed.FS

type SheetStore struct {
	SheetUrl string
	Sheet    string
}

var (
	TG_TOKEN      = os.Getenv("TELEGRAM_BOT_TOKEN")
	GOOGLE_ID     = os.Getenv("GOOGLE_CLIENT_ID")
	GOOGLE_SECRET = os.Getenv("GOOGLE_CLIENT_SECRET")
	REDIRECT_URL  = os.Getenv("GOOGLE_REDIRECT_URL") // default: http://localhost:8080/auth/callback

	oauthConfig = &oauth2.Config{
		ClientID:     GOOGLE_ID,
		ClientSecret: GOOGLE_SECRET,
		RedirectURL:  REDIRECT_URL,
		Scopes:       []string{"https://www.googleapis.com/auth/spreadsheets"},
		Endpoint:     google.Endpoint,
	}
)

func runMigrations(db *sql.DB) {
	src, err := iofs.New(migrationFS, "db/migrations")
	if err != nil {
		log.Fatal("migrate source:", err)
	}

	driver, err := sqlite.WithInstance(db, &sqlite.Config{})
	if err != nil {
		log.Fatal("migrate driver:", err)
	}

	m, err := migrate.NewWithInstance("iofs", src, "sqlite", driver)
	if err != nil {
		log.Fatal("migrate init:", err)
	}

	err = m.Up()
	if err != nil && !errors.Is(err, migrate.ErrNoChange) {
		log.Fatal("migrate up:", err)
	}

}

func initDB() *sql.DB {
	db, err := sql.Open("sqlite", "data.db")
	if err != nil {
		log.Fatal(err)
	}

	runMigrations(db)
	return db
}

func getUserGSheet(db *sql.DB, userID int64) (refreshToken string, gsheetUrl string, gsheetName string, err error) {
	row := db.QueryRow(`
		SELECT refresh_token, COALESCE(google_sheet_url, ''), COALESCE(google_sheet_name, '')
		FROM user_gsheet
		WHERE user_id = ?
		`, userID)
	err = row.Scan(&refreshToken, &gsheetUrl, &gsheetName)
	if err != nil {
		return "", "", "", err
	}

	return refreshToken, gsheetUrl, gsheetName, nil
}

// messageRow links a Telegram message to the sheet row it created.
type messageRow struct {
	SpreadsheetID string
	Range         string        // as returned by Google, eg: Sheet1!A5:D5
	Values        []interface{} // what the bot last wrote, including the date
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
	var (
		row    messageRow
		values string
	)
	err := db.QueryRow(`
		SELECT spreadsheet_id, row_range, row_values
		FROM message_row
		WHERE chat_id = ? AND message_id = ?
	`, chatID, messageID).Scan(&row.SpreadsheetID, &row.Range, &values)
	if err != nil {
		return messageRow{}, err
	}

	if err := json.Unmarshal([]byte(values), &row.Values); err != nil {
		return messageRow{}, err
	}
	return row, nil
}

var (
	errRowNotSaved = errors.New("sheet written but message row not saved")
	errRowChanged  = errors.New("sheet row was moved or changed")
)

// sheetTimeout stops a stuck Google call from blocking the bot, which handles
// one message at a time.
const sheetTimeout = 30 * time.Second

func newSheetService(ctx context.Context, refreshToken string) (*sheets.Service, error) {
	token := &oauth2.Token{RefreshToken: refreshToken}
	return sheets.NewService(ctx, option.WithTokenSource(oauthConfig.TokenSource(ctx, token)))
}

func parseEntry(text string) []interface{} {
	var entry []interface{}
	for _, v := range strings.Split(text, ",") {
		entry = append(entry, strings.TrimSpace(v))
	}
	return entry
}

// padRow returns a copy of row with empty cells added up to width.
func padRow(row []interface{}, width int) []interface{} {
	padded := append([]interface{}{}, row...)
	for len(padded) < width {
		padded = append(padded, "")
	}
	return padded
}

// rememberRow saves the values Google returned after a write, so a later edit
// can check that the row is still the same.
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
		return fmt.Errorf("%w: no updates in response", errRowNotSaved)
	}

	row := messageRow{SpreadsheetID: spreadsheetID, Range: res.Updates.UpdatedRange}
	return rememberRow(db, chatID, messageID, row, res.Updates.UpdatedData, len(values))
}

// rowStart turns "Sheet1!A5:D5" into its first cell, "Sheet1!A5", and
// "Sheet1!A5:5", which means from that cell to the end of the row.
func rowStart(rowRange string) (start, toEnd string) {
	i := strings.LastIndex(rowRange, "!") + 1 // sheet names may contain "!" or ":"
	cell, _, _ := strings.Cut(rowRange[i:], ":")
	rowNumber := strings.TrimLeft(cell, "ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	start = rowRange[:i] + cell
	return start, start + ":" + rowNumber
}

// updateRow overwrites the row a message created, but only if the row still
// holds what the bot last wrote there.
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

	values := append([]interface{}{nil}, entry...) // nil leaves the date cell alone
	width := max(len(values), len(row.Values))
	// The padding also makes sure that any extra cells we need are empty.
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

// isEntry reports whether an edited message should update a row.
func isEntry(text string) bool {
	return text != "" && !strings.HasPrefix(text, "/")
}

func editReply(err error) string {
	switch {
	case err == nil:
		return "Row updated!"
	case errors.Is(err, sql.ErrNoRows):
		return "Can't find the row for this message"
	case errors.Is(err, errRowChanged):
		return "Row was moved or changed, please edit the sheet directly"
	case errors.Is(err, errRowNotSaved):
		return "Row updated, but further edits to this message won't work"
	default:
		return "failed to update row"
	}
}

func initBot(db *sql.DB) (*tele.Bot, error) {
	pref := tele.Settings{
		Token:  TG_TOKEN,
		Poller: &tele.LongPoller{Timeout: 10 * time.Second},
		// Handle updates in order, so an edit never runs before its insert.
		Synchronous: true,
	}

	b, err := tele.NewBot(pref)
	if err != nil {
		log.Fatal(err)
		return nil, err
	}

	b.Handle("/start", func(c tele.Context) error {
		startMessage := `/auth - Authenticate Google Sheets
/token {callback_url} - set google token after auth
/status - Auth status
/use_sheet {sheet_url} {sheet_name: eg, Sheet1!A:D} - connect google sheet`

		return c.Send(startMessage)
	})

	b.Handle("/auth", func(c tele.Context) error {
		userID := c.Sender().ID
		state := strconv.FormatInt(userID, 10)
		url := oauthConfig.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.ApprovalForce)
		return c.Send("Connect Google Sheets:\n" + url)
	})

	b.Handle("/status", func(c tele.Context) error {
		userID := c.Sender().ID

		var (
			refreshToken string
			gsheetUrl    string
			gsheetName   string
		)
		row := db.QueryRow(`
		SELECT refresh_token, google_sheet_url, google_sheet_name
		FROM user_gsheet
		WHERE user_id = ?
		`, userID)
		row.Scan(&refreshToken, &gsheetUrl, &gsheetName)

		missing := []string{}
		if refreshToken == "" {
			missing = append(missing, "token")
		}
		if gsheetUrl == "" {
			missing = append(missing, "sheet")
		}

		if len(missing) == 0 {
			return c.Send("all good")
		}

		missingMsg := strings.Join(missing, ", ")

		return c.Send(fmt.Sprintf("%s not connected. Use /auth and /use_sheet", missingMsg))
	})

	b.Handle("/use_sheet", func(c tele.Context) error {
		sheetUrl := c.Args()[0]
		sheet := c.Args()[1]
		// todo: validate

		userID := c.Sender().ID

		_, err := db.Exec(`
			UPDATE user_gsheet SET
				google_sheet_url = ?,
				google_sheet_name = ?
			WHERE user_id = ?
		`, sheetUrl, sheet, userID)
		if err != nil {
			log.Println("save google sheet error:", err)
			return c.Send("save google sheet error")
		}

		return c.Send("saved")
	})

	b.Handle("/token", func(c tele.Context) error {
		callbackUrl := c.Args()[0]
		if callbackUrl == "" {
			return c.Send("url is empty")
		}

		u, err := url.Parse(callbackUrl)
		if err != nil {
			log.Println("url.Parse err:", err)
			return c.Send("url format error")
		}

		q := u.Query()
		code := q.Get("code")

		ctx, cancel := context.WithTimeout(context.Background(), sheetTimeout)
		defer cancel()

		token, err := oauthConfig.Exchange(ctx, code)
		if err != nil {
			log.Println("error oauth exchange:", err)
			return c.Send("oauth exchange error")
		}

		userID := c.Sender().ID

		_, err = db.Exec(`
			INSERT INTO user_gsheet(user_id, refresh_token) VALUES (?, ?)
			ON CONFLICT(user_id) DO UPDATE SET refresh_token = excluded.refresh_token
		`,
			userID, token.RefreshToken,
		)
		if err != nil {
			log.Println("store token error:", err)
			return c.Send("store token error")
		}

		return c.Send("Google sheets connected")
	})

	b.Handle(tele.OnText, func(c tele.Context) error {
		userID := c.Sender().ID

		ctx, cancel := context.WithTimeout(context.Background(), sheetTimeout)
		defer cancel()

		refreshToken, gsheetUrl, gsheetName, err := getUserGSheet(db, userID)
		if err != nil {
			log.Println("getUserGSheet error:", err)
		}

		if refreshToken == "" {
			return c.Send("not authenticated")
		}

		sheetService, err := newSheetService(ctx, refreshToken)
		if err != nil {
			fmt.Println("error initializing sheet service")
			return c.Send("internal server error")
		}

		re := regexp.MustCompile(`/spreadsheets/d/([a-zA-Z0-9-_]+)`)
		matches := re.FindStringSubmatch(gsheetUrl)
		if len(matches) < 2 {
			fmt.Println("error extract sheet id:", gsheetUrl)
			return c.Send("unable to extract sheet id")
		}
		spreadSheetId := matches[1]

		msg := c.Message()
		err = insertRow(ctx, db, sheetService, spreadSheetId, gsheetName, msg.Chat.ID, msg.ID, parseEntry(msg.Text))
		if errors.Is(err, errRowNotSaved) {
			log.Println("failed to save message row:", err)
			return c.Send("Row inserted, but editing this message won't update it")
		}
		if err != nil {
			log.Println("failed to insert row:", err)
			return c.Send("failed to insert row")
		}

		return c.Send("Row inserted!")
	})

	b.Handle(tele.OnEdited, func(c tele.Context) error {
		msg := c.Message()
		if !isEntry(msg.Text) {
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

		sheetService, err := newSheetService(ctx, refreshToken)
		if err != nil {
			log.Println("error initializing sheet service:", err)
			return c.Send("failed to update row")
		}

		err = updateRow(ctx, db, sheetService, msg.Chat.ID, msg.ID, parseEntry(msg.Text))
		if err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, errRowChanged) {
			log.Println("failed to update row:", err)
		}
		return c.Send(editReply(err))
	})

	return b, nil
}

// func startCallbackServer(bot *tele.Bot) {
// 	http.HandleFunc("/auth/callback", func(w http.ResponseWriter, r *http.Request) {
// 		state := r.URL.Query().Get("state")
// 		code := r.URL.Query().Get("code")
//
// 		userID, err := strconv.ParseInt(state, 10, 64)
// 		if err != nil {
// 			log.Println("unparseable userID:", err)
// 			http.Error(w, "bad request", http.StatusBadRequest)
// 			return
// 		}
//
// 		token, err := oauthConfig.Exchange(r.Context(), code)
// 		if err != nil {
// 			log.Println("error oauth exchange:", err)
// 			http.Error(w, "internal server error", http.StatusInternalServerError)
// 			return
// 		}
//
// 		tokenStore[userID] = token
//
// 		bot.Send(&tele.Chat{ID: userID}, "Google sheets connected")
// 		fmt.Fprintln(w, "Auth successful. Can close this tab.")
// 	})
//
// 	go http.ListenAndServe(":8080", nil)
// }

func validateEnv() {
	missing := []string{}
	if TG_TOKEN == "" {
		missing = append(missing, "TELEGRAM_BOT_TOKEN")
	}
	if GOOGLE_ID == "" {
		missing = append(missing, "GOOGLE_CLIENT_ID")
	}
	if GOOGLE_SECRET == "" {
		missing = append(missing, "GOOGLE_CLIENT_SECRET")
	}
	if REDIRECT_URL == "" {
		missing = append(missing, "GOOGLE_REDIRECT_URL")
	}
	if len(missing) > 0 {
		log.Fatalf("missing required env vars: %v", missing)
	}
}

func main() {
	validateEnv()
	db := initDB()

	bot, err := initBot(db)
	if err != nil {
		log.Fatal("error initBot():", err)
		return
	}

	// startCallbackServer(bot)

	bot.Start()
}
