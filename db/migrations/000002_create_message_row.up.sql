CREATE TABLE message_row (
  chat_id INTEGER NOT NULL,
  message_id INTEGER NOT NULL,
  spreadsheet_id TEXT NOT NULL,
  row_range TEXT NOT NULL,
  row_values TEXT NOT NULL,
  PRIMARY KEY (chat_id, message_id)
);
