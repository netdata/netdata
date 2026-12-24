// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"compress/gzip"
	"crypto/sha256"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/internal/ingest"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"
)

func (c *Collector) receiverServer() *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/metrics", c.receiver())
	return &http.Server{
		Handler:           mux,
		MaxHeaderBytes:    8192,
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       4 * time.Second,
		WriteTimeout:      4 * time.Second,
		IdleTimeout:       5 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
}

func (c *Collector) receiver() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("x-netdata-java-token")
		hash := sha256.Sum256([]byte(token))
		c.mu.Lock()
		admitted, ok := c.credentials[hash]
		c.mu.Unlock()
		if len(token) != 64 || !ok {
			http.Error(w, "unrecognized Java credential", http.StatusUnauthorized)
			return
		}

		if r.Header.Get("Content-Type") != "application/x-protobuf" {
			http.Error(w, "protobuf required", http.StatusUnsupportedMediaType)
			return
		}
		const maxRequest = 384 << 10
		var body io.Reader = http.MaxBytesReader(w, r.Body, maxRequest)
		if encoding := r.Header.Get("Content-Encoding"); encoding != "" {
			if encoding != "gzip" {
				http.Error(w, "unsupported encoding", http.StatusUnsupportedMediaType)
				return
			}
			gz, err := gzip.NewReader(body)
			if err != nil {
				http.Error(w, "invalid gzip", http.StatusBadRequest)
				return
			}
			defer gz.Close()
			body = gz
		}
		// Bound both compressed and decompressed exports before protobuf decoding.
		data, err := io.ReadAll(io.LimitReader(body, maxRequest+1))
		if err != nil || len(data) > maxRequest {
			http.Error(w, "invalid or oversized payload", http.StatusBadRequest)
			return
		}
		var req collectorv1.ExportMetricsServiceRequest
		if err := proto.Unmarshal(data, &req); err != nil {
			http.Error(w, "invalid protobuf", http.StatusBadRequest)
			return
		}
		if !matchesAdmission(&req, admitted) {
			http.Error(w, "Java resource does not match credential", http.StatusForbidden)
			return
		}
		c.mu.Lock()
		current, stillAdmitted := c.credentials[hash]
		policy, err := c.policy()
		if stillAdmitted && err == nil && !policy.Allows(current.uid) {
			c.revokeLocked(current.instance)
			stillAdmitted = false
		}
		if !stillAdmitted || current != admitted || err != nil || r.Context().Err() != nil {
			c.mu.Unlock()
			http.Error(w, "Java credential retired", http.StatusUnauthorized)
			return
		}
		result, ingestErr := c.ingress.Ingest(&req, c.now())
		c.mu.Unlock()
		response := &collectorv1.ExportMetricsServiceResponse{}
		if ingestErr != nil {
			response.PartialSuccess = &collectorv1.ExportMetricsPartialSuccess{RejectedDataPoints: int64(result.Rejected), ErrorMessage: "Unsupported or invalid Java metric data"}
		}
		data, _ = proto.Marshal(response)
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(data)
	}
}

func matchesAdmission(req *collectorv1.ExportMetricsServiceRequest, expected admission) bool {
	instance, application, ok := ingest.Identity(req)
	return ok && application == expected.application && instance == expected.instance
}
