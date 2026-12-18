package internal

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Routes returns the server's full handler: every endpoint, wrapped in CORS and metrics.
func (a *App) Routes() http.Handler {
	mux := http.NewServeMux()
	a.InitServerEndpoints(mux)
	return MetricsMiddleware(CorsMiddleware(mux))
}

// Initializes all server endpoints and any protected middleware
func (a *App) InitServerEndpoints(mux *http.ServeMux) {
	// API Key protected routes
	mux.HandleFunc("POST /transcript", a.apiKeyMiddleware(a.decompressionMiddleware(a.handlePostTranscript)))
	mux.HandleFunc("GET /membership/{channelName}", a.apiKeyMiddleware(a.handleGetMembershipKeys))
	mux.HandleFunc("POST /membership/{channelName}", a.apiKeyMiddleware(a.handleCreateMembershipKey))
	mux.HandleFunc("DELETE /membership/{channelName}", a.apiKeyMiddleware(a.handleDeleteMembershipKeys))
	mux.HandleFunc("GET /membership", a.apiKeyMiddleware(a.handleGetAllMembershipKeys))

	// Public routes
	mux.HandleFunc("GET /status", a.getStatusHandler)
	handleQuery(mux, "GET /info", a.handleGetInfo)
	handleQuery(mux, "GET /statuscheck", a.handleStatusCheck)
	mux.HandleFunc("GET /healthcheck", a.handleHealthCheck)
	mux.Handle("/metrics", promhttp.Handler())

	// Membership protected public routes (only the members transcript is protected)
	handleQuery(mux, "GET /stream/{id}", a.membershipMiddleware(a.handleGetStreamMetadata))
	handleQuery(mux, "GET /transcript/{id}", a.membershipMiddleware(a.handleGetTranscript))
	handleQuery(mux, "GET /transcripts", a.membershipMiddleware(a.handleSearchTranscripts))
	handleQuery(mux, "GET /graph/{id}", a.membershipMiddleware(a.handleGetGraphByID))
	handleQuery(mux, "GET /graph", a.membershipMiddleware(a.handleGetGraphAll))
	mux.HandleFunc("GET /membership/verify", a.membershipMiddleware(a.handleVerifyMembershipKey))
}

// handleQuery registers a route whose database work is bounded by the query
// timeout. Its timeout counter starts at zero so Prometheus sees the series
// before the first timeout; otherwise increase() and rate() miss that first one.
func handleQuery(mux *http.ServeMux, pattern string, handler http.HandlerFunc) {
	queryTimeouts.WithLabelValues(pattern)
	mux.HandleFunc(pattern, handler)
}

// Checks if the membership key is valid. If valid, injects the authorized channel
// (and the key's expiry) into the request context. Continues if the key is valid or invalid.
//
//	r.Context().Value(AuthorizedChannelKey) -> channel string, ok bool
func (a *App) membershipMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("X-Membership-Key")
		if key == "" {
			next(w, r)
			return
		}

		ctx := r.Context()
		channel, expiresAt, err := a.VerifyMembershipKey(ctx, key)
		if err != nil {
			// Never log the key itself: it is a credential.
			slog.Error("failed to verify membership key", "err", err)
			next(w, r)
			return
		}
		if channel == "" { // Invalid Key
			next(w, r)
			return
		}

		// Valid Key -> Inject AuthorizedChannel
		ctx = context.WithValue(ctx, AuthorizedChannelKey, channel)
		ctx = context.WithValue(ctx, authorizedKeyExpiryKey, expiresAt)
		next(w, r.WithContext(ctx))
	}
}

// Checks the API key and returns 401 if it is missing or wrong. An empty
// configured key rejects everything; config validation refuses to start with one.
func (a *App) apiKeyMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Compare fixed-length hashes in constant time so neither the key's
		// contents nor its length leak through response timing.
		want := sha256.Sum256([]byte(a.config.APIKey))
		got := sha256.Sum256([]byte(r.Header.Get("X-API-Key")))
		if a.config.APIKey == "" || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			writeError(w, http.StatusUnauthorized, "Unauthorized")
			return
		}
		next(w, r)
	}
}

// Decompresses gzip/zstd bodies and limits the body to a.maxUploadBytes, both
// before and after decompression, so a small compressed upload can't expand
// into gigabytes of memory.
func (a *App) decompressionMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		limit := a.maxUploadBytes
		body := http.MaxBytesReader(w, r.Body, limit)
		switch encoding := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding"))); encoding {
		case "", "identity":
			r.Body = body
		case "gzip":
			reader, err := gzip.NewReader(body)
			if err != nil {
				writeError(w, http.StatusBadRequest, "Invalid gzip body")
				return
			}
			defer reader.Close()
			r.Body = http.MaxBytesReader(w, reader, limit)
		case "zstd":
			reader, err := zstd.NewReader(body,
				zstd.WithDecoderConcurrency(1),
				zstd.WithDecoderMaxMemory(uint64(limit)),
			)
			if err != nil {
				writeError(w, http.StatusBadRequest, "Invalid zstd body")
				return
			}
			defer reader.Close()
			r.Body = http.MaxBytesReader(w, io.NopCloser(reader), limit)
		default:
			writeError(w, http.StatusUnsupportedMediaType, "Unsupported Content-Encoding. Use gzip or zstd.")
			return
		}
		next(w, r)
	}
}

// Adds the necessary CORS headers to all responses.
// Accepts any origin.
func CorsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-API-Key, X-Membership-Key, Authorization")
		// Let browsers cache the preflight. Requests that send X-Membership-Key
		// otherwise need an extra OPTIONS round trip almost every time.
		// Browsers cap this (Chrome at 2 hours).
		w.Header().Set("Access-Control-Max-Age", "86400")

		// Answer preflight requests, which browsers send before the real request.
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// queryContext bounds how long a request may spend in the database.
func (a *App) queryContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), a.queryTimeout)
}

// writeQueryError reports a failed database call: 503 if it hit the query
// timeout, nothing if the client disconnected, otherwise 500.
func writeQueryError(w http.ResponseWriter, r *http.Request, ctx context.Context, message string, err error, attrs ...any) {
	switch {
	case r.Context().Err() != nil:
		// The client went away; there's no one to answer.
		slog.Debug("client disconnected during query", append(attrs, "route", routeLabel(r))...)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		queryTimeouts.WithLabelValues(routeLabel(r)).Inc()
		slog.Warn("query timed out", append(attrs, "route", routeLabel(r))...)
		writeError(w, http.StatusServiceUnavailable, "The query took too long. Try a more specific search.")
	default:
		slog.Error(message, append(attrs, "err", err)...)
		writeError(w, http.StatusInternalServerError, message)
	}
}

// checkSearchText enforces the search text length limit and writes a 400 when it's exceeded.
func checkSearchText(w http.ResponseWriter, q QueryData) bool {
	if len([]rune(q.SearchText)) > maxSearchTextLength {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("Search text must be at most %d characters", maxSearchTextLength))
		return false
	}
	return true
}

// Adds the transcript to the database. Handles duplicate transcripts. Protected by API key.
func (a *App) handlePostTranscript(w http.ResponseWriter, r *http.Request) {
	var input TranscriptInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		// zstd rejects frames that declare a window larger than the limit before decoding anything.
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) || errors.Is(err, zstd.ErrWindowSizeExceeded) || errors.Is(err, zstd.ErrDecoderSizeExceeded) {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("Request body is larger than %d MiB", a.maxUploadBytes>>20))
			return
		}
		slog.Warn("failed to decode post transcript body", "err", err)
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if input.ID == "" || input.Streamer == "" || input.Date == "" || input.StreamType == "" {
		writeError(w, http.StatusBadRequest, "Missing required fields: id, streamer, date, streamType")
		return
	}

	if _, err := time.Parse("2006-01-02", input.Date); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid date format. Expected YYYY-MM-DD")
		return
	}

	streamType, ok := canonicalStreamType(input.StreamType)
	if !ok {
		writeError(w, http.StatusBadRequest, "Invalid streamType. Expected one of: "+strings.Join(streamTypes, ", "))
		return
	}
	input.StreamType = streamType

	if err := a.insertTranscript(r.Context(), &input); err != nil {
		slog.Error("failed to insert transcript", "id", input.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "Failed to save transcript")
		return
	}

	writeJSON(w, http.StatusCreated, map[string]string{"status": "ok", "id": input.ID})
}

// Returns a single transcript in json format. Membership is protected.
func (a *App) handleGetTranscript(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Transcript ID is required")
		return
	}

	ctx, cancel := a.queryContext(r)
	defer cancel()
	transcript, notFound, err := a.retrieveTranscript(ctx, id)
	if err != nil {
		if notFound {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeQueryError(w, r, ctx, "Failed to retrieve transcript", err, "id", id)
		return
	}

	writeJSON(w, http.StatusOK, transcript)
}

// Performs a filtered search across all transcripts. Membership is protected.
func (a *App) handleSearchTranscripts(w http.ResponseWriter, r *http.Request) {
	queryData := parseQueryData(r)
	if !checkSearchText(w, queryData) {
		return
	}

	ctx, cancel := a.queryContext(r)
	defer cancel()
	results, err := a.queryTranscripts(ctx, queryData)
	if err != nil {
		writeQueryError(w, r, ctx, "Failed to search transcripts", err, "params", queryData)
		return
	}

	writeJSON(w, http.StatusOK, results)
}

// Returns time-frequency data for one transcript based on the query parameters. Membership is protected.
func (a *App) handleGetGraphByID(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Transcript ID is required")
		return
	}

	queryData := parseQueryData(r)
	// Text that is only punctuation is allowed and returns an empty graph, as the client expects.
	if queryData.SearchText == "" {
		writeError(w, http.StatusBadRequest, "Search text is required")
		return
	}
	if !checkSearchText(w, queryData) {
		return
	}

	ctx, cancel := a.queryContext(r)
	defer cancel()
	graphData, err := a.querySingleGraph(ctx, id, queryData)
	if err != nil {
		writeQueryError(w, r, ctx, "Failed to get graph data", err, "id", id, "params", queryData)
		return
	}

	writeJSON(w, http.StatusOK, graphData)
}

// Returns date-frequency data across all filtered transcripts. Membership is protected.
func (a *App) handleGetGraphAll(w http.ResponseWriter, r *http.Request) {
	queryData := parseQueryData(r)
	// Text that is only punctuation is allowed and returns an empty graph, as the client expects.
	if queryData.SearchText == "" {
		writeError(w, http.StatusBadRequest, "Search text is required")
		return
	}
	if !checkSearchText(w, queryData) {
		return
	}

	ctx, cancel := a.queryContext(r)
	defer cancel()
	graphData, err := a.queryAllGraphs(ctx, queryData)
	if err != nil {
		writeQueryError(w, r, ctx, "Failed to get graph data", err, "params", queryData)
		return
	}

	writeJSON(w, http.StatusOK, graphData)
}

// Returns the metadata for a single stream. Membership is protected.
func (a *App) handleGetStreamMetadata(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Transcript ID is required")
		return
	}

	ctx, cancel := a.queryContext(r)
	defer cancel()
	streamData, notFound, err := a.retrieveStreamMetadata(ctx, id)
	if err != nil {
		if notFound {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeQueryError(w, r, ctx, "Failed to get stream metadata", err, "id", id)
		return
	}

	writeJSON(w, http.StatusOK, streamData)
}

// Returns a list of all streams. Open
func (a *App) handleGetInfo(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := a.queryContext(r)
	defer cancel()
	results, err := a.retrieveAllStreams(ctx)
	if err != nil {
		writeQueryError(w, r, ctx, "Failed to retrieve streams", err)
		return
	}

	writeJSON(w, http.StatusOK, results)
}

func (a *App) getStatusHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version":   a.Version,
		"buildTime": a.BuildTime,
	})
}

// Returns the total number of transcripts. Open
func (a *App) handleStatusCheck(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := a.queryContext(r)
	defer cancel()

	var count int
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(id) FROM transcripts").Scan(&count); err != nil {
		writeQueryError(w, r, ctx, "Failed to get status", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"transcriptCount": count})
}

// Returns a simple OK. Open. Database errors are logged, never sent to the client.
func (a *App) handleHealthCheck(w http.ResponseWriter, r *http.Request) {
	if err := a.db.PingContext(r.Context()); err != nil {
		slog.Error("health check failed: database ping", "err", err)
		writeError(w, http.StatusServiceUnavailable, "unhealthy")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// keyList turns key -> expiry into a list ordered by expiry, oldest first.
func keyList(keys map[string]time.Time) []KeyResponse {
	resp := make([]KeyResponse, 0, len(keys))
	for k, v := range keys {
		resp = append(resp, KeyResponse{Key: k, ExpiresAt: v.UTC().Format(time.RFC3339)})
	}
	slices.SortFunc(resp, func(x, y KeyResponse) int { return strings.Compare(x.ExpiresAt, y.ExpiresAt) })
	return resp
}

// Returns all active keys for a channel. Protected by API key.
func (a *App) handleGetMembershipKeys(w http.ResponseWriter, r *http.Request) {
	channel := r.PathValue("channelName")
	if channel == "" {
		writeError(w, http.StatusBadRequest, "Channel name is required")
		return
	}

	keys, err := a.GetMembershipKeys(r.Context(), channel)
	if err != nil {
		slog.Error("failed to get membership keys", "channel", channel, "err", err)
		writeError(w, http.StatusInternalServerError, "Failed to get keys")
		return
	}
	writeJSON(w, http.StatusOK, keyList(keys))
}

// Creates a new key for a channel. Protected by API key.
func (a *App) handleCreateMembershipKey(w http.ResponseWriter, r *http.Request) {
	channel := r.PathValue("channelName")
	if channel == "" {
		writeError(w, http.StatusBadRequest, "Channel name is required")
		return
	}

	// Only allow keys for channels in the config.
	if !slices.Contains(a.config.Membership, channel) {
		writeError(w, http.StatusBadRequest, "Channel not found in config")
		return
	}

	key, expiry, err := a.CreateMembershipKey(r.Context(), channel)
	if err != nil {
		slog.Error("failed to create membership key", "channel", channel, "err", err)
		writeError(w, http.StatusInternalServerError, "Failed to create key")
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"key":       key,
		"expiresAt": expiry.UTC().Format(time.RFC3339),
	})
}

// Deletes all keys for a channel. Protected by API key.
func (a *App) handleDeleteMembershipKeys(w http.ResponseWriter, r *http.Request) {
	channel := r.PathValue("channelName")
	if channel == "" {
		writeError(w, http.StatusBadRequest, "Channel name is required")
		return
	}

	if err := a.DeleteMembershipKeys(r.Context(), channel); err != nil {
		slog.Error("failed to delete membership keys", "channel", channel, "err", err)
		writeError(w, http.StatusInternalServerError, "Failed to delete keys")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// Returns all active keys for all channels. Protected by API key.
func (a *App) handleGetAllMembershipKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := a.GetAllMembershipKeys(r.Context())
	if err != nil {
		slog.Error("failed to get all membership keys", "err", err)
		writeError(w, http.StatusInternalServerError, "Failed to get all keys")
		return
	}

	resp := make(map[string][]KeyResponse, len(keys))
	for channel, kMap := range keys {
		resp[channel] = keyList(kMap)
	}
	writeJSON(w, http.StatusOK, resp)
}

// Reports which channel the X-Membership-Key header unlocks and when it expires. Open
func (a *App) handleVerifyMembershipKey(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Membership-Key") == "" {
		writeError(w, http.StatusUnauthorized, "Missing X-Membership-Key header")
		return
	}

	// membershipMiddleware already checked the key and stored the result.
	channel, ok := r.Context().Value(AuthorizedChannelKey).(string)
	expiry, hasExpiry := r.Context().Value(authorizedKeyExpiryKey).(time.Time)
	if !ok || !hasExpiry {
		writeError(w, http.StatusUnauthorized, "Invalid or expired key")
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"channel":   channel,
		"expiresAt": expiry.UTC().Format(time.RFC3339),
	})
}

// --- HTTP Helper Functions ---

// writeJSON sends data as JSON with the given status. Headers must be set
// before WriteHeader, or they are silently dropped.
func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		slog.Error("failed to write JSON response", "err", err)
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
