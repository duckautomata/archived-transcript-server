package internal

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// srtTimestamp matches the start of an SRT timing line, e.g. "00:00:01,000 --> 00:00:04,000".
var srtTimestamp = regexp.MustCompile(`^(\d+):(\d{2}):(\d{2})(?:[,.]\d+)?\s*-->`)

// parseSRTStart returns the "hh:mm:ss" start time if line is an SRT timing line.
func parseSRTStart(line string) (string, bool) {
	if !strings.Contains(line, "-->") {
		return "", false
	}
	m := srtTimestamp.FindStringSubmatch(line)
	if m == nil {
		return "", false
	}
	hours, err := strconv.Atoi(m[1])
	if err != nil {
		return "", false
	}
	return fmt.Sprintf("%02d:%s:%s", hours, m[2], m[3]), true
}

// Parses raw SRT content into a slice of TranscriptLine.
//
// It works line by line rather than splitting on blank lines, so extra blank
// lines, a missing index line, a byte order mark, or old Mac line endings don't
// cause cues to be dropped.
func parseSRTForLines(srtContent string) []TranscriptLine {
	srtContent = strings.TrimPrefix(srtContent, "\uFEFF")
	srtContent = strings.ReplaceAll(srtContent, "\r\n", "\n")
	srtContent = strings.ReplaceAll(srtContent, "\r", "\n")
	rows := strings.Split(srtContent, "\n")

	lines := make([]TranscriptLine, 0, len(rows)/4)
	for i := 0; i < len(rows); i++ {
		start, ok := parseSRTStart(strings.TrimSpace(rows[i]))
		if !ok {
			continue // index numbers, blank lines and anything malformed
		}

		// The cue's text runs until a blank line or the next timing line.
		var text []string
		nextIsTimestamp := false
		for i+1 < len(rows) {
			next := strings.TrimSpace(rows[i+1])
			if next == "" {
				break
			}
			if _, ok := parseSRTStart(next); ok {
				nextIsTimestamp = true
				break
			}
			text = append(text, next)
			i++
		}
		// With no blank line between cues, the next cue's index number is the last text line.
		if nextIsTimestamp && len(text) > 0 && isAllDigits(text[len(text)-1]) {
			text = text[:len(text)-1]
		}

		if joined := strings.Join(text, " "); joined != "" {
			lines = append(lines, TranscriptLine{Start: start, Text: joined})
		}
	}
	return lines
}

func isAllDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// maxSearchTextLength caps search text, which ends up in compiled patterns and FTS queries.
const maxSearchTextLength = 500

// Parses query parameters and the authorized channel from the request.
func parseQueryData(r *http.Request) QueryData {
	q := r.URL.Query()
	authorizedChannel, ok := r.Context().Value(AuthorizedChannelKey).(string)
	if !ok {
		authorizedChannel = ""
	}

	return QueryData{
		SearchText:        q.Get("searchText"),
		MatchWholeWord:    q.Get("matchWholeWord") == "true",
		Streamer:          q.Get("streamer"),
		StreamTitle:       q.Get("streamTitle"),
		FromDate:          q.Get("fromDate"),
		ToDate:            q.Get("toDate"),
		StreamTypes:       q["streamType"],
		AuthorizedChannel: authorizedChannel,
	}
}

// Builds the filter conditions (joined with AND, without a leading WHERE) and
// their arguments. The result is never empty: the membership restriction is
// always included.
func buildFilterQuery(queryData QueryData) (string, []any) {
	var conds []string
	var args []any

	if queryData.Streamer != "" {
		conds = append(conds, "t.streamer = ?")
		args = append(args, queryData.Streamer)
	}
	if queryData.StreamTitle != "" {
		conds = append(conds, "t.title LIKE ?")
		args = append(args, "%"+queryData.StreamTitle+"%")
	}
	if queryData.FromDate != "" {
		conds = append(conds, "t.date >= ?")
		args = append(args, queryData.FromDate)
	}
	if queryData.ToDate != "" {
		conds = append(conds, "t.date <= ?")
		args = append(args, queryData.ToDate)
	}
	if len(queryData.StreamTypes) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(queryData.StreamTypes)), ", ")
		conds = append(conds, "t.stream_type IN ("+placeholders+")")
		for _, st := range queryData.StreamTypes {
			args = append(args, st)
		}
	}

	conds = append(conds, membershipCondition(queryData.AuthorizedChannel))
	if queryData.AuthorizedChannel != "" {
		args = append(args, queryData.AuthorizedChannel)
	}

	return strings.Join(conds, " AND "), args
}

// membershipCondition hides Members streams, except those of the authorized
// channel. When authorizedChannel is set, the condition takes it as one argument.
func membershipCondition(authorizedChannel string) string {
	if authorizedChannel == "" {
		return "t.stream_type != '" + MembersStreamType + "'"
	}
	return "(t.stream_type != '" + MembersStreamType + "' OR t.streamer = ?)"
}

// wholeWordPattern matches cleanSearch as a whole word inside clean (normalized) text.
func wholeWordPattern(cleanSearch string) string {
	return `\b` + regexp.QuoteMeta(cleanSearch) + `\b`
}

// newMatchCounter returns a function that counts how often cleanSearch occurs in
// a line of clean text. Whole-word counting uses the shared regex cache; a plain
// substring count doesn't need a regex at all.
func newMatchCounter(cleanSearch string, matchWholeWord bool) (func(string) int, error) {
	if !matchWholeWord {
		return func(text string) int { return strings.Count(text, cleanSearch) }, nil
	}
	re, err := patternCache.get(wholeWordPattern(cleanSearch))
	if err != nil {
		return nil, err
	}
	return func(text string) int { return len(re.FindAllStringIndex(text, -1)) }, nil
}

// Formats a search string as an FTS5 phrase query.
func buildFTSQuery(searchText string) string {
	return `"` + normalizeText(searchText) + `"`
}

// Cleans text for searching.
func normalizeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsPunct(r) {
			b.WriteRune(' ')
		} else {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// canonicalStreamType returns the canonical spelling of streamType, matched
// case-insensitively, and whether it is a known type. This keeps "members"
// from being stored as a public stream.
func canonicalStreamType(streamType string) (string, bool) {
	streamType = strings.TrimSpace(streamType)
	for _, known := range streamTypes {
		if strings.EqualFold(streamType, known) {
			return known, true
		}
	}
	return streamType, false
}
