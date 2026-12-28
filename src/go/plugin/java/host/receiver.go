// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"compress/gzip"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"time"

	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

const (
	contentTypeProtobuf = "application/x-protobuf"
	maxExportSize       = 384 << 10
)

func (h *Host) newReceiverServer() *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+protocol.MetricsPath, h.handleExport)
	return &http.Server{
		Handler:           mux,
		ConnContext:       withAccount,
		MaxHeaderBytes:    8192,
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       4 * time.Second,
		WriteTimeout:      4 * time.Second,
		IdleTimeout:       5 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
}

func (h *Host) handleExport(w http.ResponseWriter, r *http.Request) {
	// Recognize the JVM before reading anything else that the sender controls.
	reg, id, err := h.recognize(r)
	if err != nil {
		w.Header().Set("Connection", "close")
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	export, status, err := decodeExport(w, r)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	response, ok := reg.ingestExport(r, id, export)
	if !ok {
		http.Error(w, "Java process no longer monitored", http.StatusForbidden)
		return
	}
	data, _ := proto.Marshal(response)
	w.Header().Set("Content-Type", contentTypeProtobuf)
	_, _ = w.Write(data)
}

var errUnrecognized = errors.New("unrecognized Java process")

// recognize returns the JVM that sent the request, and the job that collects from
// it. The kernel names the account that owns the connection, and procfs confirms
// that this account runs the reported process. The marker proves that Netdata
// loaded the agent into it.
func (h *Host) recognize(r *http.Request) (*Registration, procfs.ID, error) {
	id, ok := procfs.ParseID(r.Header.Get(protocol.ProcessHeader))
	if !ok {
		return nil, procfs.ID{}, errUnrecognized
	}
	account := r.Context().Value(accountKey{}).(uint32)
	status, err := procfs.ReadStatus(procfs.Path(h.sys.ProcDir, id.PID, ""))
	if err != nil || status.Mixed || status.UID != account {
		return nil, procfs.ID{}, errUnrecognized
	}
	// Read after the account. The marked process existed before the request, so
	// the account belongs to it when it still exists now.
	if start, err := procfs.StartTime(h.sys.ProcDir, id.PID); err != nil || start != id.StartTime {
		return nil, procfs.ID{}, errUnrecognized
	}
	if marked, err := marker.Exists(h.sys.MarkerDir, id); err != nil || !marked {
		return nil, procfs.ID{}, errUnrecognized
	}
	reg := h.collector(id)
	if reg == nil {
		reg = h.adopt(id)
	}
	if reg == nil {
		return nil, procfs.ID{}, errUnrecognized
	}
	return reg, id, nil
}

// collector returns the job that has admitted the JVM, or nil.
func (h *Host) collector(id procfs.ID) *Registration {
	h.mu.Lock()
	defer h.mu.Unlock()
	instance := id.String()
	for _, reg := range h.registrations {
		if reg.ingress.Admitted(instance) {
			return reg
		}
	}
	return nil
}

// ownsMarkedJVM reports whether any export of this account can be accepted. It
// reads the markers, because clients can connect before the first list.
func (h *Host) ownsMarkedJVM(account uint32) bool {
	marked, err := marker.Living(h.sys.ProcDir, h.sys.MarkerDir)
	return err == nil && slices.ContainsFunc(marked, func(id procfs.ID) bool {
		status, err := procfs.ReadStatus(procfs.Path(h.sys.ProcDir, id.PID, ""))
		return err == nil && status.UID == account
	})
}

// adopt admits a JVM that was loaded before its job started, without waiting for
// the next list of processes. Procfs, not the export, names its application. It
// returns nil when no job collects from this application.
func (h *Host) adopt(id procfs.ID) *Registration {
	p, err := jvm.Inspect(h.sys.ProcDir, id.PID)
	if err != nil || p == nil || p.ID != id || !p.Eligible {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	reg := h.loader(p.Application)
	if reg != nil {
		reg.ingress.Restore(id.String(), p.Application.Name)
	}
	return reg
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

// ingestExport stores the export and prepares the reply. It fails when the
// admission ended while the request was being read, also when another job has
// followed.
func (reg *Registration) ingestExport(
	r *http.Request,
	id procfs.ID,
	export *collectorv1.ExportMetricsServiceRequest,
) (*collectorv1.ExportMetricsServiceResponse, bool) {
	h := reg.host
	h.mu.Lock()
	defer h.mu.Unlock()
	instance := id.String()
	if !reg.ingress.Admitted(instance) || r.Context().Err() != nil {
		return nil, false
	}
	response := &collectorv1.ExportMetricsServiceResponse{}
	if result, err := reg.ingress.Ingest(instance, export, h.sys.Now()); err != nil {
		response.PartialSuccess = &collectorv1.ExportMetricsPartialSuccess{
			RejectedDataPoints: int64(result.Rejected),
			ErrorMessage:       "Unsupported or invalid Java metric data",
		}
	}
	return response, true
}
