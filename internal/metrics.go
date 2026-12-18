package internal

import (
	"context"
	"database/sql"
	"math"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// durationBuckets spans fast lookups (1ms) up to the 60s query timeout.
var durationBuckets = []float64{
	0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, // sub-second
	1, 2.5, 5, 10, 20, 30, 60, // seconds
}

var (
	httpRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "at_http_requests_total",
		Help: "HTTP requests handled, by route and status code.",
	}, []string{"route", "code"})

	httpRequestDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "at_http_request_duration_seconds",
		Help:    "Time spent handling HTTP requests, by route.",
		Buckets: durationBuckets,
	}, []string{"route"})

	httpRequestsInFlight = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "at_http_requests_in_flight",
		Help: "HTTP requests currently being handled.",
	})

	queryTimeouts = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "at_query_timeouts_total",
		Help: "Requests whose database work was cut off by the query timeout, by route.",
	}, []string{"route"})
)

// routeLabel names the route a request matched, without its path values, so
// the label stays low-cardinality: "GET /transcript/{id}", not one per ID.
func routeLabel(r *http.Request) string {
	switch {
	case r.Pattern != "":
		return r.Pattern
	case r.Method == http.MethodOptions:
		return "OPTIONS (preflight)"
	default:
		return "unmatched"
	}
}

// statusRecorder captures the status code a handler writes.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

// MetricsMiddleware records a request count, status code and duration for every
// request. Wrap it around the whole handler so 404s, 405s and CORS preflights
// are counted too.
func MetricsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		httpRequestsInFlight.Inc()
		defer httpRequestsInFlight.Dec()

		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)

		code := rec.status
		if code == 0 {
			if r.Context().Err() != nil {
				code = 499 // client went away before a response was written
			} else {
				code = http.StatusOK
			}
		}
		// ServeMux sets r.Pattern on this same request while routing it.
		route := routeLabel(r)
		httpRequests.WithLabelValues(route, strconv.Itoa(code)).Inc()
		httpRequestDuration.WithLabelValues(route).Observe(time.Since(start).Seconds())
	})
}

// RegisterDBMetrics exports connection pool stats plus the transcript count and
// database file size. Call it once, from main: registering twice fails.
func RegisterDBMetrics(db *sql.DB, dbPath string) error {
	transcripts := prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "at_transcripts",
		Help: "Number of transcripts in the database.",
	}, func() float64 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM transcripts").Scan(&n); err != nil {
			return math.NaN()
		}
		return float64(n)
	})

	size := prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "at_database_size_bytes",
		Help: "Size of the database file plus its write-ahead log.",
	}, func() float64 {
		var total int64
		for _, p := range []string{dbPath, dbPath + "-wal"} {
			if info, err := os.Stat(p); err == nil {
				total += info.Size()
			}
		}
		return float64(total)
	})

	for _, c := range []prometheus.Collector{
		collectors.NewDBStatsCollector(db, "transcripts"),
		transcripts,
		size,
	} {
		if err := prometheus.Register(c); err != nil {
			return err
		}
	}
	return nil
}
