package internal

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
)

// maxContextsPerTranscript caps how many matching lines a search returns per transcript.
const maxContextsPerTranscript = 20

// sqliteConnector opens SQLite connections for database/sql. The pool opens
// connections lazily, so every per-connection setting (the PRAGMAs and the
// regexp() function) is applied in ConnectHook. Running the PRAGMAs once
// through db.Exec would only configure whichever connection ran them.
type sqliteConnector struct {
	dsn    string
	driver *sqlite3.SQLiteDriver
}

func (c *sqliteConnector) Connect(context.Context) (driver.Conn, error) {
	return c.driver.Open(c.dsn)
}

func (c *sqliteConnector) Driver() driver.Driver {
	return c.driver
}

// Opens the database, creates the tables and FTS5 index if needed, and warms the OS file cache.
func InitDB(path string, config DatabaseConfig) (*sql.DB, error) {
	config = config.withDefaults()
	pragmas := config.pragmas()

	db := sql.OpenDB(&sqliteConnector{
		// _txlock=immediate makes write transactions take the write lock when they
		// begin. Two writers then queue on busy_timeout instead of one failing with
		// SQLITE_BUSY when it tries to upgrade a read lock.
		dsn: path + "?_txlock=immediate",
		driver: &sqlite3.SQLiteDriver{
			ConnectHook: func(conn *sqlite3.SQLiteConn) error {
				if err := conn.RegisterFunc("regexp", sqlRegexp, true); err != nil {
					return fmt.Errorf("failed to register regexp function: %w", err)
				}
				for _, pragma := range pragmas {
					if _, err := conn.Exec(pragma, nil); err != nil {
						return fmt.Errorf("failed to set pragma '%s': %w", pragma, err)
					}
				}
				return nil
			},
		},
	})

	// SQLite connections don't go stale, and closing one throws away its page
	// cache, so keep them open for the life of the process.
	db.SetMaxOpenConns(config.MaxOpenConns)
	db.SetMaxIdleConns(config.MaxOpenConns)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	schema := `
	CREATE TABLE IF NOT EXISTS transcripts (
		id TEXT PRIMARY KEY,
		streamer TEXT,
		date TEXT,
		title TEXT,
		stream_type TEXT
	);

	CREATE TABLE IF NOT EXISTS transcript_lines (
		rowid INTEGER PRIMARY KEY,
		transcript_id TEXT NOT NULL,
		start_time TEXT,
		text TEXT,
		clean_text TEXT,
		FOREIGN KEY(transcript_id) REFERENCES transcripts(id) ON DELETE CASCADE
	);

	-- Create FTS5 virtual table to index the 'clean_text' column
	CREATE VIRTUAL TABLE IF NOT EXISTS transcript_search USING fts5(
		clean_text,
		content='transcript_lines',
		content_rowid='rowid',
		tokenize = 'porter unicode61 remove_diacritics 2'
	);

	-- Triggers to keep FTS table in sync with transcript_lines
	CREATE TRIGGER IF NOT EXISTS tl_ai AFTER INSERT ON transcript_lines BEGIN
		INSERT INTO transcript_search(rowid, clean_text) VALUES (new.rowid, new.clean_text);
	END;
	CREATE TRIGGER IF NOT EXISTS tl_ad AFTER DELETE ON transcript_lines BEGIN
		INSERT INTO transcript_search(transcript_search, rowid, clean_text) VALUES ('delete', old.rowid, old.clean_text);
	END;
	CREATE TRIGGER IF NOT EXISTS tl_au AFTER UPDATE ON transcript_lines BEGIN
		INSERT INTO transcript_search(transcript_search, rowid, clean_text) VALUES ('delete', old.rowid, old.clean_text);
		INSERT INTO transcript_search(rowid, clean_text) VALUES (new.rowid, new.clean_text);
	END;

	CREATE TABLE IF NOT EXISTS membership_keys (
		key TEXT PRIMARY KEY,
		channel TEXT NOT NULL,
		created_at TEXT NOT NULL
	);

	-- Add indexes to improve performance on large datasets
	CREATE INDEX IF NOT EXISTS idx_transcript_lines_transcript_id ON transcript_lines(transcript_id);
	CREATE INDEX IF NOT EXISTS idx_transcripts_date ON transcripts(date);
	`

	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create database schema: %w", err)
	}

	// Refresh query planner statistics. SQLite recommends running this on startup.
	_, _ = db.Exec("PRAGMA optimize")

	if !isMemoryDB(path) {
		go warmFileCache(path)
	}

	return db, nil
}

// isMemoryDB reports whether path names an in-memory database, which has no file to warm.
func isMemoryDB(path string) bool {
	return path == ":memory:" || strings.Contains(path, "mode=memory")
}

// warmFileCache reads the database file once so its pages are in the OS file
// cache before the first search. Every connection reads through that cache (and
// through mmap), so this helps all of them, including the FTS index.
func warmFileCache(path string) {
	start := time.Now()
	f, err := os.Open(path)
	if err != nil {
		slog.Warn("failed to open database file for cache warm-up", "path", path, "err", err)
		return
	}
	defer f.Close()
	n, err := io.Copy(io.Discard, f)
	if err != nil {
		slog.Warn("failed to warm database file cache", "path", path, "err", err)
		return
	}
	slog.Info("warmed database file cache", "path", path, "bytes", n, "duration", time.Since(start))
}

// Inserts a transcript into the database. Overwrites any existing transcript with the same ID.
func (a *App) insertTranscript(ctx context.Context, data *TranscriptInput) error {
	// Using a transaction ensures this is an atomic operation.
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	// 1. Manually delete transcript lines first.
	// Explicit deletion also ensures the FTS triggers fire to clean up the search index.
	_, err = tx.ExecContext(ctx, "DELETE FROM transcript_lines WHERE transcript_id = ?", data.ID)
	if err != nil {
		return fmt.Errorf("failed to delete existing transcript lines: %w", err)
	}

	// 2. Delete existing transcript metadata
	_, err = tx.ExecContext(ctx, "DELETE FROM transcripts WHERE id = ?", data.ID)
	if err != nil {
		return fmt.Errorf("failed to delete existing transcript: %w", err)
	}

	// 3. Insert new transcript metadata
	_, err = tx.ExecContext(ctx, "INSERT INTO transcripts (id, streamer, date, title, stream_type) VALUES (?, ?, ?, ?, ?)",
		data.ID, data.Streamer, data.Date, data.StreamTitle, data.StreamType)
	if err != nil {
		return fmt.Errorf("failed to insert new transcript metadata: %w", err)
	}

	// Parse the SRT content to get individual lines.
	lines := parseSRTForLines(data.SrtTranscript)
	if len(lines) == 0 {
		// It's valid to have a transcript with no lines, so just commit metadata.
		return tx.Commit()
	}

	// Prepare statement for efficient bulk insertion of transcript lines.
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO transcript_lines (transcript_id, start_time, text, clean_text) VALUES (?, ?, ?, ?)")
	if err != nil {
		return fmt.Errorf("failed to prepare statement for lines: %w", err)
	}
	defer stmt.Close()

	for _, line := range lines {
		cleanText := normalizeText(line.Text)
		_, err := stmt.ExecContext(ctx, data.ID, line.Start, line.Text, cleanText)
		if err != nil {
			return fmt.Errorf("failed to insert transcript line: %w", err)
		}
	}

	// Commit the transaction to save all changes.
	return tx.Commit()
}

// canAccess reports whether the request's membership (if any) may see a transcript.
func canAccess(ctx context.Context, streamer, streamType string) bool {
	if streamType != MembersStreamType {
		return true
	}
	authorizedChannel, ok := ctx.Value(AuthorizedChannelKey).(string)
	return ok && authorizedChannel == streamer
}

// Retrieves a transcript from the database with the given ID.
// notFound and err are used to differentiate between a 404 and 500 error.
// notFound && err -> 404 | !notFound && err -> 500 | !notFound && !err -> 200
func (a *App) retrieveTranscript(ctx context.Context, id string) (transcriptOutput TranscriptOutput, notFound bool, err error) {
	row := a.db.QueryRowContext(ctx,
		"SELECT id, streamer, date, title, stream_type FROM transcripts WHERE id = ?",
		id,
	)
	err = row.Scan(&transcriptOutput.ID, &transcriptOutput.Streamer, &transcriptOutput.Date, &transcriptOutput.StreamTitle, &transcriptOutput.StreamType)
	if err == sql.ErrNoRows {
		return TranscriptOutput{}, true, fmt.Errorf("transcript with id '%s' not found", id)
	}
	if err != nil {
		return TranscriptOutput{}, false, fmt.Errorf("failed to retrieve transcript metadata: %w", err)
	}

	// Members transcripts the caller can't see are reported as missing.
	if !canAccess(ctx, transcriptOutput.Streamer, transcriptOutput.StreamType) {
		return TranscriptOutput{}, true, fmt.Errorf("transcript with id '%s' not found", id)
	}

	// Retrieve all lines for the transcript, ordered by time. rowid breaks ties
	// between lines that start in the same second, keeping them in upload order.
	rows, err := a.db.QueryContext(ctx, "SELECT start_time, text FROM transcript_lines WHERE transcript_id = ? ORDER BY start_time, rowid", id)
	if err != nil {
		return TranscriptOutput{}, false, fmt.Errorf("failed to query transcript lines: %w", err)
	}
	defer rows.Close()

	var lines []TranscriptLine
	for rows.Next() {
		var line TranscriptLine
		if err := rows.Scan(&line.Start, &line.Text); err != nil {
			return TranscriptOutput{}, false, fmt.Errorf("failed to scan transcript line: %w", err)
		}
		line.ID = strconv.Itoa(len(lines))
		lines = append(lines, line)
	}

	if err := rows.Err(); err != nil {
		return TranscriptOutput{}, false, fmt.Errorf("error during rows iteration: %w", err)
	}

	transcriptOutput.TranscriptLines = lines
	return transcriptOutput, false, nil
}

// Retrieves a stream's metadata from the database with the given ID.
// notFound and err are used to differentiate between a 404 and 500 error.
// notFound && err -> 404 | !notFound && err -> 500 | !notFound && !err -> 200
func (a *App) retrieveStreamMetadata(ctx context.Context, id string) (metadataOutput StreamMetadataOutput, notFound bool, err error) {
	var output StreamMetadataOutput

	row := a.db.QueryRowContext(ctx,
		"SELECT id, streamer, date, title, stream_type FROM transcripts WHERE id = ?",
		id,
	)
	err = row.Scan(&output.ID, &output.Streamer, &output.Date, &output.StreamTitle, &output.StreamType)
	if err == sql.ErrNoRows {
		return StreamMetadataOutput{}, true, fmt.Errorf("stream with id '%s' not found", id)
	}
	if err != nil {
		return StreamMetadataOutput{}, false, fmt.Errorf("failed to retrieve stream metadata: %w", err)
	}

	// Members streams the caller can't see are reported as missing.
	if !canAccess(ctx, output.Streamer, output.StreamType) {
		return StreamMetadataOutput{}, true, fmt.Errorf("stream with id '%s' not found", id)
	}

	return output, false, nil
}

// Retrieves all available streams in the database.
func (a *App) retrieveAllStreams(ctx context.Context) ([]StreamMetadataOutput, error) {
	rows, err := a.db.QueryContext(ctx, "SELECT id, streamer, date, title, stream_type FROM transcripts ORDER BY date DESC")
	if err != nil {
		return nil, fmt.Errorf("failed to query all streams: %w", err)
	}
	defer rows.Close()

	var results []StreamMetadataOutput
	for rows.Next() {
		var s StreamMetadataOutput
		if err := rows.Scan(&s.ID, &s.Streamer, &s.Date, &s.StreamTitle, &s.StreamType); err != nil {
			return nil, fmt.Errorf("failed to scan stream metadata: %w", err)
		}
		results = append(results, s)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error during rows iteration: %w", err)
	}

	return results, nil
}

// Retrieves the streams that match the query. When there is search text, each
// stream also gets up to maxContextsPerTranscript matching lines, and streams
// without a matching line are left out.
func (a *App) queryTranscripts(ctx context.Context, queryData QueryData) (TranscriptSearchOutput, error) {
	results := make([]*TranscriptSearch, 0)
	filters, filterArgs := buildFilterQuery(queryData)

	if queryData.SearchText == "" {
		rows, err := a.db.QueryContext(ctx,
			"SELECT t.id, t.streamer, t.date, t.title, t.stream_type FROM transcripts t WHERE "+filters+" ORDER BY t.date DESC, t.id",
			filterArgs...)
		if err != nil {
			return TranscriptSearchOutput{}, fmt.Errorf("failed to query transcripts metadata: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			res := &TranscriptSearch{Contexts: []SearchContext{}}
			if err := rows.Scan(&res.ID, &res.Streamer, &res.Date, &res.Title, &res.StreamType); err != nil {
				return TranscriptSearchOutput{}, fmt.Errorf("failed to scan metadata row: %w", err)
			}
			results = append(results, res)
		}
		if err := rows.Err(); err != nil {
			return TranscriptSearchOutput{}, fmt.Errorf("error iterating metadata rows: %w", err)
		}
		return TranscriptSearchOutput{Result: results}, nil
	}

	cleanSearch := normalizeText(queryData.SearchText)
	if cleanSearch == "" {
		// Search text that is only punctuation can't match anything.
		return TranscriptSearchOutput{Result: results}, nil
	}

	// One pass over the FTS index finds every matching line and numbers the lines
	// within each transcript. Only rowids go through the sort; the text is read
	// afterwards for the few lines kept as contexts, which keeps the sort small
	// when a common word matches millions of lines.
	args := []any{buildFTSQuery(cleanSearch)}
	var wholeWord string
	if queryData.MatchWholeWord {
		// The same pattern, run against the same clean text, as the graph endpoints.
		wholeWord = " AND regexp(?, tl.clean_text)"
		args = append(args, wholeWordPattern(cleanSearch))
	}
	args = append(args, filterArgs...)

	query := `
		WITH matches AS (
			SELECT
				tl.rowid AS line_id,
				tl.transcript_id,
				ROW_NUMBER() OVER (PARTITION BY tl.transcript_id ORDER BY tl.start_time, tl.rowid) AS rn
			FROM transcript_search ts
			JOIN transcript_lines tl ON tl.rowid = ts.rowid
			JOIN transcripts t ON t.id = tl.transcript_id
			WHERE ts.clean_text MATCH ?` + wholeWord + ` AND ` + filters + `
		)
		SELECT t.id, t.streamer, t.date, t.title, t.stream_type, l.start_time, l.text
		FROM matches m
		JOIN transcript_lines l ON l.rowid = m.line_id
		JOIN transcripts t ON t.id = m.transcript_id
		WHERE m.rn <= ` + strconv.Itoa(maxContextsPerTranscript) + `
		ORDER BY t.date DESC, t.id, m.rn`

	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		return TranscriptSearchOutput{}, fmt.Errorf("failed to execute search query: %w", err)
	}
	defer rows.Close()

	var current *TranscriptSearch
	for rows.Next() {
		var res TranscriptSearch
		var line SearchContext
		if err := rows.Scan(&res.ID, &res.Streamer, &res.Date, &res.Title, &res.StreamType, &line.StartTime, &line.Line); err != nil {
			return TranscriptSearchOutput{}, fmt.Errorf("failed to scan search row: %w", err)
		}
		// Rows arrive grouped by transcript, so a new ID starts a new result.
		if current == nil || current.ID != res.ID {
			res.Contexts = make([]SearchContext, 0, 4)
			current = &res
			results = append(results, current)
		}
		current.Contexts = append(current.Contexts, line)
	}
	if err := rows.Err(); err != nil {
		return TranscriptSearchOutput{}, fmt.Errorf("error iterating search rows: %w", err)
	}

	return TranscriptSearchOutput{Result: results}, nil
}

// Retrieves a list of points of where the query matches in the transcript for the given ID.
// x-axis: time "hh:mm:ss" | y-axis: number of matches
func (a *App) querySingleGraph(ctx context.Context, id string, queryData QueryData) (GraphOutput, error) {
	cleanSearch := normalizeText(queryData.SearchText)
	if cleanSearch == "" {
		return GraphOutput{Result: []GraphDataPoint{}}, nil
	}
	counter, err := newMatchCounter(cleanSearch, queryData.MatchWholeWord)
	if err != nil {
		return GraphOutput{}, fmt.Errorf("failed to compile regex: %w", err)
	}

	// A transcript's lines are inserted in one transaction, so their rowids form
	// one contiguous range. Bounding the FTS scan to that range lets FTS5 skip
	// the rest of the index: a common word drops from ~0.4s to a few ms on the
	// prod data. The transcript_id check keeps the result exact regardless.
	query := `
		SELECT tl.start_time, tl.clean_text
		FROM transcript_search ts
		JOIN transcript_lines tl ON tl.rowid = ts.rowid
		JOIN transcripts t ON t.id = tl.transcript_id
		WHERE ts.clean_text MATCH ?
		  AND ts.rowid BETWEEN (SELECT min(rowid) FROM transcript_lines WHERE transcript_id = ?)
		                   AND (SELECT max(rowid) FROM transcript_lines WHERE transcript_id = ?)
		  AND tl.transcript_id = ? AND ` + membershipCondition(queryData.AuthorizedChannel)
	args := []any{buildFTSQuery(cleanSearch), id, id, id}
	if queryData.AuthorizedChannel != "" {
		args = append(args, queryData.AuthorizedChannel)
	}

	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		return GraphOutput{}, fmt.Errorf("failed to query graph data: %w", err)
	}
	defer rows.Close()

	timeCounts := make(map[string]int)
	for rows.Next() {
		var startTime, cleanText string
		if err := rows.Scan(&startTime, &cleanText); err != nil {
			return GraphOutput{}, fmt.Errorf("failed to scan graph data row: %w", err)
		}
		if n := counter(cleanText); n > 0 {
			timeCounts[startTime] += n
		}
	}
	if err := rows.Err(); err != nil {
		return GraphOutput{}, fmt.Errorf("error iterating graph rows: %w", err)
	}

	return GraphOutput{Result: sortedPoints(timeCounts)}, nil
}

// Retrieves a list of points of where the query matches in the transcript for all transcripts.
// x-axis: date "YYYY-MM-DD" | y-axis: number of matches for that day
func (a *App) queryAllGraphs(ctx context.Context, queryData QueryData) (GraphOutput, error) {
	cleanSearch := normalizeText(queryData.SearchText)
	if cleanSearch == "" {
		return GraphOutput{Result: []GraphDataPoint{}}, nil
	}
	counter, err := newMatchCounter(cleanSearch, queryData.MatchWholeWord)
	if err != nil {
		return GraphOutput{}, fmt.Errorf("failed to compile regex: %w", err)
	}

	filters, filterArgs := buildFilterQuery(queryData)
	query := `
		SELECT t.date, tl.clean_text
		FROM transcript_search ts
		JOIN transcript_lines tl ON tl.rowid = ts.rowid
		JOIN transcripts t ON t.id = tl.transcript_id
		WHERE ts.clean_text MATCH ? AND ` + filters
	args := append([]any{buildFTSQuery(cleanSearch)}, filterArgs...)

	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		return GraphOutput{}, fmt.Errorf("failed to query graph data: %w", err)
	}
	defer rows.Close()

	dateCounts := make(map[string]int)
	for rows.Next() {
		var date, cleanText string
		if err := rows.Scan(&date, &cleanText); err != nil {
			return GraphOutput{}, fmt.Errorf("failed to scan graph data row: %w", err)
		}
		if n := counter(cleanText); n > 0 {
			dateCounts[date] += n
		}
	}
	if err := rows.Err(); err != nil {
		return GraphOutput{}, fmt.Errorf("error iterating graph rows: %w", err)
	}

	return GraphOutput{Result: sortedPoints(dateCounts)}, nil
}

// sortedPoints turns x -> count into graph points sorted by x.
func sortedPoints(counts map[string]int) []GraphDataPoint {
	points := make([]GraphDataPoint, 0, len(counts))
	for x, y := range counts {
		points = append(points, GraphDataPoint{X: x, Y: y})
	}
	sort.Slice(points, func(i, j int) bool {
		return points[i].X < points[j].X
	})
	return points
}
