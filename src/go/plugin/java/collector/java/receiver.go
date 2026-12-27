// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"compress/gzip"
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"

	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/internal/ingest"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

const (
	contentTypeProtobuf = "application/x-protobuf"
	maxExportSize       = 384 << 10
)

func (c *Collector) newReceiverServer() *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+protocol.MetricsPath, c.handleExport)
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

func (c *Collector) handleExport(w http.ResponseWriter, r *http.Request) {
	// Authenticate before reading anything the sender controls.
	hash, admitted, ok := c.authenticate(r)
	if !ok {
		http.Error(w, "unrecognized Java credential", http.StatusUnauthorized)
		return
	}
	export, status, err := decodeExport(w, r)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if !admitted.matches(export) {
		http.Error(w, "Java resource does not match credential", http.StatusForbidden)
		return
	}
	response, ok := c.ingestExport(r, hash, admitted, export)
	if !ok {
		http.Error(w, "Java credential retired", http.StatusUnauthorized)
		return
	}
	data, _ := proto.Marshal(response)
	w.Header().Set("Content-Type", contentTypeProtobuf)
	_, _ = w.Write(data)
}

func (c *Collector) authenticate(r *http.Request) (tokenHash, admission, bool) {
	token := r.Header.Get(protocol.TokenHeader)
	hash := hashToken(token)
	c.mu.Lock()
	admitted, ok := c.credentials[hash]
	c.mu.Unlock()
	return hash, admitted, ok && protocol.ValidToken(token)
}

// decodeExport returns the HTTP status to reply with when it refuses the request.
func decodeExport(w http.ResponseWriter, r *http.Request) (*collectorv1.ExportMetricsServiceRequest, int, error) {
	if r.Header.Get("Content-Type") != contentTypeProtobuf {
		return nil, http.StatusUnsupportedMediaType, errors.New("protobuf required")
	}
	var body io.Reader = http.MaxBytesReader(w, r.Body, maxExportSize)
	switch r.Header.Get("Content-Encoding") {
	case "":
	case "gzip":
		gz, err := gzip.NewReader(body)
		if err != nil {
			return nil, http.StatusBadRequest, errors.New("invalid gzip")
		}
		defer gz.Close()
		body = gz
	default:
		return nil, http.StatusUnsupportedMediaType, errors.New("unsupported encoding")
	}
	// Bound both compressed and decompressed exports before protobuf decoding.
	data, err := io.ReadAll(io.LimitReader(body, maxExportSize+1))
	if err != nil || len(data) > maxExportSize {
		return nil, http.StatusBadRequest, errors.New("invalid or oversized payload")
	}
	export := new(collectorv1.ExportMetricsServiceRequest)
	if err := proto.Unmarshal(data, export); err != nil {
		return nil, http.StatusBadRequest, errors.New("invalid protobuf")
	}
	return export, http.StatusOK, nil
}

func (a admission) matches(export *collectorv1.ExportMetricsServiceRequest) bool {
	instance, application, ok := ingest.Identity(export)
	return ok && application == a.application && instance == a.instance
}

// ingestExport stores the export and prepares the reply. It fails when the
// admission was revoked while the request was being read.
func (c *Collector) ingestExport(
	r *http.Request,
	hash tokenHash,
	admitted admission,
	export *collectorv1.ExportMetricsServiceRequest,
) (*collectorv1.ExportMetricsServiceResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if current, ok := c.credentials[hash]; !ok || current != admitted || r.Context().Err() != nil {
		return nil, false
	}
	response := &collectorv1.ExportMetricsServiceResponse{}
	if result, err := c.ingress.Ingest(export, c.now()); err != nil {
		response.PartialSuccess = &collectorv1.ExportMetricsPartialSuccess{
			RejectedDataPoints: int64(result.Rejected),
			ErrorMessage:       "Unsupported or invalid Java metric data",
		}
	}
	return response, true
}
