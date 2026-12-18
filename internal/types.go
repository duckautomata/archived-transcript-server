package internal

import (
	"database/sql"
	"time"
)

type Config struct {
	APIKey     string         `yaml:"api_key"`
	Membership []string       `yaml:"membership"`
	KeyTTLDays int            `yaml:"key_ttl_days"`
	Database   DatabaseConfig `yaml:"database"`
}

type DatabaseConfig struct {
	JournalMode   string `yaml:"journal_mode"`
	BusyTimeoutMS int    `yaml:"busy_timeout_ms"`
	Synchronous   string `yaml:"synchronous"`
	CacheSizeKB   int    `yaml:"cache_size_kb"`
	TempStore     string `yaml:"temp_store"`
	MmapSizeBytes *int64 `yaml:"mmap_size_bytes"` // nil means the default; 0 turns mmap off
	MaxOpenConns  int    `yaml:"max_open_conns"`
}

// QueryTimeout is the longest a single request may spend in the database.
// Searches for very common words can scan millions of lines; past this point
// the query is interrupted and the client gets a 503.
const QueryTimeout = 60 * time.Second

// MaxUploadBytes caps a transcript upload, measured after decompression.
const MaxUploadBytes = 100 << 20 // 100 MiB

// App holds application-wide dependencies
type App struct {
	db           *sql.DB
	config       Config
	Version      string
	BuildTime    string
	queryTimeout time.Duration
	// maxUploadBytes is MaxUploadBytes; a field so tests can lower it.
	maxUploadBytes int64
}

func NewApp(db *sql.DB, config Config, version, buildTime string) *App {
	return &App{
		db:             db,
		config:         config,
		Version:        version,
		BuildTime:      buildTime,
		queryTimeout:   QueryTimeout,
		maxUploadBytes: MaxUploadBytes,
	}
}

// MembersStreamType marks transcripts that are only visible with a valid membership key.
const MembersStreamType = "Members"

// streamTypes are the stream types an upload may use. They match the types the
// data uploader and the client know about.
var streamTypes = []string{"Video", "Stream", MembersStreamType, "Twitch", "TwitchVod", "External"}

// TranscriptInput is the structure for the POST /transcript request.
type TranscriptInput struct {
	Streamer      string `json:"streamer"`
	Date          string `json:"date"` // YYYY-MM-DD
	StreamType    string `json:"streamType"`
	StreamTitle   string `json:"streamTitle"`
	ID            string `json:"id"`
	SrtTranscript string `json:"srt"`
}

// TranscriptOutput is the structure for the GET /transcript/:id response.
type TranscriptOutput struct {
	Streamer        string           `json:"streamer"`
	Date            string           `json:"date"` // YYYY-MM-DD
	StreamType      string           `json:"streamType"`
	StreamTitle     string           `json:"streamTitle"`
	ID              string           `json:"id"`
	TranscriptLines []TranscriptLine `json:"transcriptLines"`
}

// TranscriptSearchOutput is the response for the GET /transcripts search.
type TranscriptSearchOutput struct {
	Result []*TranscriptSearch `json:"result"`
}

// GraphOutput is the response for the GET /graph and GET /graph/:id response.
type GraphOutput struct {
	Result []GraphDataPoint `json:"result"`
}

type StreamMetadataOutput struct {
	Streamer    string `json:"streamer"`
	Date        string `json:"date"` // YYYY-MM-DD
	StreamType  string `json:"streamType"`
	StreamTitle string `json:"streamTitle"`
	ID          string `json:"id"`
}

// TranscriptSearch is the data for a single transcript that matches the criteria
type TranscriptSearch struct {
	ID         string          `json:"id"`
	Streamer   string          `json:"streamer"`
	Date       string          `json:"date"` // YYYY-MM-DD
	StreamType string          `json:"streamType"`
	Title      string          `json:"title"`
	Contexts   []SearchContext `json:"contexts"`
}

// SearchContext is returned in the /transcripts search results.
type SearchContext struct {
	StartTime string `json:"startTime"`
	Line      string `json:"line"`
}

// TranscriptLine is the structure for a single line of a transcript.
type TranscriptLine struct {
	ID    string `json:"id"`
	Start string `json:"start"` // hh:mm:ss
	Text  string `json:"text"`
}

// GraphDataPoint is a generic struct for all graph data.
type GraphDataPoint struct {
	X string `json:"x"` // Can be "hh:mm:ss" or "YYYY-MM-DD"
	Y int    `json:"y"`
}

type KeyResponse struct {
	Key       string `json:"key"`
	ExpiresAt string `json:"expiresAt"`
}

type QueryData struct {
	SearchText        string
	MatchWholeWord    bool
	Streamer          string
	StreamTitle       string
	FromDate          string
	ToDate            string
	StreamTypes       []string
	AuthorizedChannel string
}

type ContextKey string

const (
	// AuthorizedChannelKey holds the channel (string) a valid membership key unlocks.
	AuthorizedChannelKey ContextKey = "authorizedChannel"
	// authorizedKeyExpiryKey holds when that membership key expires (time.Time).
	authorizedKeyExpiryKey ContextKey = "authorizedKeyExpiry"
)
