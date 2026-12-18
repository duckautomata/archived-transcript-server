package internal

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseSRT(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected []TranscriptLine
	}{
		{
			name:  "Basic SRT",
			input: "1\n00:00:01,000 --> 00:00:04,000\nHello world\n\n2\n00:00:05,000 --> 00:00:08,000\nNext line",
			expected: []TranscriptLine{
				{Start: "00:00:01", Text: "Hello world"},
				{Start: "00:00:05", Text: "Next line"},
			},
		},
		{
			name:  "SRT with multiline text",
			input: "1\n00:00:01,000 --> 00:00:04,000\nHello\nworld\n\n",
			expected: []TranscriptLine{
				{Start: "00:00:01", Text: "Hello world"},
			},
		},
		{
			name:     "Empty input",
			input:    "",
			expected: []TranscriptLine{},
		},
		{
			name:     "Bad timestamp format ignored",
			input:    "1\nBAD_TIMESTAMP --> 00:00:04,000\nHello\n\n",
			expected: []TranscriptLine{}, // Should skip block
		},
		{
			name:  "Mixed valid and invalid blocks",
			input: "1\n00:00:01,000 --> 00:00:04,000\nGood\n\n2\nBAD --> BAD\nBad\n\n3\n00:00:05,000 --> 00:00:08,000\nAlso Good",
			expected: []TranscriptLine{
				{Start: "00:00:01", Text: "Good"},
				{Start: "00:00:05", Text: "Also Good"},
			},
		},
		{
			name:  "Extra blank lines between cues",
			input: "1\n00:00:01,000 --> 00:00:02,000\nhello\n\n\n\n2\n00:00:03,000 --> 00:00:04,000\nworld\n",
			expected: []TranscriptLine{
				{Start: "00:00:01", Text: "hello"},
				{Start: "00:00:03", Text: "world"},
			},
		},
		{
			name:  "Byte order mark and CRLF line endings",
			input: "\uFEFF1\r\n00:00:01,000 --> 00:00:02,000\r\nhello\r\n\r\n2\r\n00:00:03,000 --> 00:00:04,000\r\nworld\r\n",
			expected: []TranscriptLine{
				{Start: "00:00:01", Text: "hello"},
				{Start: "00:00:03", Text: "world"},
			},
		},
		{
			name:  "Old Mac CR line endings",
			input: "1\r00:00:01,000 --> 00:00:02,000\rhello\r\r2\r00:00:03,000 --> 00:00:04,000\rworld",
			expected: []TranscriptLine{
				{Start: "00:00:01", Text: "hello"},
				{Start: "00:00:03", Text: "world"},
			},
		},
		{
			name:  "Missing index lines",
			input: "00:00:01,000 --> 00:00:02,000\nhello\n\n00:00:03,000 --> 00:00:04,000\nworld",
			expected: []TranscriptLine{
				{Start: "00:00:01", Text: "hello"},
				{Start: "00:00:03", Text: "world"},
			},
		},
		{
			name:  "No blank line between cues",
			input: "1\n00:00:01,000 --> 00:00:02,000\nhello\n2\n00:00:03,000 --> 00:00:04,000\nworld",
			expected: []TranscriptLine{
				{Start: "00:00:01", Text: "hello"},
				{Start: "00:00:03", Text: "world"},
			},
		},
		{
			name:  "Cue text that is only a number is kept",
			input: "1\n00:00:01,000 --> 00:00:02,000\n100\n\n2\n00:00:03,000 --> 00:00:04,000\nworld",
			expected: []TranscriptLine{
				{Start: "00:00:01", Text: "100"},
				{Start: "00:00:03", Text: "world"},
			},
		},
		{
			name:  "Single-digit hour, dot separator, no milliseconds",
			input: "1\n1:02:03.500 --> 1:02:04.000\nfirst\n\n2\n01:02:05 --> 01:02:06\nsecond",
			expected: []TranscriptLine{
				{Start: "01:02:03", Text: "first"},
				{Start: "01:02:05", Text: "second"},
			},
		},
		{
			name:  "Indented multiline text is trimmed per line",
			input: "1\n00:00:01,000 --> 00:00:02,000\n  Hello  \n  world  \n",
			expected: []TranscriptLine{
				{Start: "00:00:01", Text: "Hello world"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseSRTForLines(tt.input)
			// Handle nil slice matching if expected is empty but got is nil or vice versa
			if len(got) == 0 && len(tt.expected) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tt.expected) {
				t.Errorf("parseSRTForLines() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestNormalizeText(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"Hello World", "hello world"},
		{"Hello, World!", "hello world"},
		{"  Spaces  ", "spaces"},
		{"Mixed CASE and Punc.!", "mixed case and punc"},
		{"New\nLines", "new lines"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := normalizeText(tt.input)
			if got != tt.expected {
				t.Errorf("normalizeText(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}
}

func TestBuildFilterQuery(t *testing.T) {
	t.Run("stream types become placeholders", func(t *testing.T) {
		query, args := buildFilterQuery(QueryData{StreamTypes: []string{"Video", "Short"}})
		if !strings.Contains(query, "t.stream_type IN (?, ?)") {
			t.Errorf("Expected comma separated placeholders, got: %s", query)
		}
		if len(args) != 2 {
			t.Errorf("Expected 2 args, got %d", len(args))
		}
	})

	t.Run("members are always hidden without a key", func(t *testing.T) {
		query, args := buildFilterQuery(QueryData{})
		if query != "t.stream_type != 'Members'" || len(args) != 0 {
			t.Errorf("got %q with args %v", query, args)
		}
	})

	t.Run("authorized channel is the last argument", func(t *testing.T) {
		query, args := buildFilterQuery(QueryData{Streamer: "A", FromDate: "2024-01-01", AuthorizedChannel: "A"})
		want := "t.streamer = ? AND t.date >= ? AND (t.stream_type != 'Members' OR t.streamer = ?)"
		if query != want {
			t.Errorf("query = %q, want %q", query, want)
		}
		if !reflect.DeepEqual(args, []any{"A", "2024-01-01", "A"}) {
			t.Errorf("args = %v", args)
		}
	})
}

func TestMatchCounter(t *testing.T) {
	tests := []struct {
		search    string
		wholeWord bool
		text      string
		want      int
	}{
		{"foo", true, "foo", 1},
		{"foo", true, "food", 0},
		{"foo", false, "food", 1},
		{"foo", false, "foo food foofoo", 4},
		{"the", true, "the theme of the day", 2},
		{"a b", true, "a b a b", 2},
		{"c", true, "c c c", 3},
	}
	for _, tt := range tests {
		count, err := newMatchCounter(tt.search, tt.wholeWord)
		if err != nil {
			t.Fatalf("newMatchCounter(%q) failed: %v", tt.search, err)
		}
		if got := count(tt.text); got != tt.want {
			t.Errorf("count(%q in %q, wholeWord=%v) = %d, want %d", tt.search, tt.text, tt.wholeWord, got, tt.want)
		}
	}
}

func TestCanonicalStreamType(t *testing.T) {
	tests := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"Members", "Members", true},
		{"members", "Members", true},
		{" MEMBERS ", "Members", true},
		{"twitchvod", "TwitchVod", true},
		{"Video", "Video", true},
		{"Short", "Short", false},
		{"", "", false},
	}
	for _, tt := range tests {
		got, ok := canonicalStreamType(tt.in)
		if got != tt.want || ok != tt.wantOK {
			t.Errorf("canonicalStreamType(%q) = %q, %v; want %q, %v", tt.in, got, ok, tt.want, tt.wantOK)
		}
	}
}

func TestRegexCache_EvictsLeastRecentlyUsed(t *testing.T) {
	c := newRegexCache(2)
	a1, _ := c.get("a")
	c.get("b")
	c.get("a") // "a" is now the most recently used, so "b" is evicted next
	c.get("c")

	if c.len() != 2 {
		t.Fatalf("cache holds %d patterns, want 2", c.len())
	}
	if _, ok := c.items["b"]; ok {
		t.Error(`"b" should have been evicted`)
	}
	if a2, _ := c.get("a"); a2 != a1 {
		t.Error(`"a" should still be cached and return the same compiled regex`)
	}
}

func TestRegexCache_InvalidPattern(t *testing.T) {
	c := newRegexCache(2)
	if _, err := c.get("("); err == nil {
		t.Fatal("expected an error for an invalid pattern")
	}
	if c.len() != 0 {
		t.Error("invalid patterns must not be cached")
	}
}

func TestRegexCache_Concurrent(t *testing.T) {
	c := newRegexCache(8)
	done := make(chan struct{})
	for g := 0; g < 8; g++ {
		go func(g int) {
			defer func() { done <- struct{}{} }()
			for i := 0; i < 200; i++ {
				re, err := c.get(wholeWordPattern(string(rune('a' + (g+i)%16))))
				if err != nil || re == nil {
					t.Errorf("get failed: %v", err)
					return
				}
			}
		}(g)
	}
	for g := 0; g < 8; g++ {
		<-done
	}
	if c.len() > 8 {
		t.Errorf("cache grew past its capacity: %d", c.len())
	}
}
