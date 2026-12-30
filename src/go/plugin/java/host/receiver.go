// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"log"
	"maps"
	"net/http"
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
	maxDecoding         = 4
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
	body, status, err := readBody(w, r)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	response, status, err := reg.ingestBody(r, id, body)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	data, _ := proto.Marshal(response)
	w.Header().Set("Content-Type", contentTypeProtobuf)
	_, _ = w.Write(data)
}

var errUnrecognized = errors.New("unrecognized Java process")

// recognize returns the JVM that sent the request, and the job that collects from
// it. The kernel names the account that owns the connection, and procfs confirms
// that this account runs the reported process.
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
	// Read after the account. The reported process existed before the request, so
	// the account belongs to it when it still exists now.
	if start, err := procfs.StartTime(h.sys.ProcDir, id.PID); err != nil || start != id.StartTime {
		return nil, procfs.ID{}, errUnrecognized
	}
	reg := h.admitted(id)
	if reg == nil {
		reg = h.adopt(id, account)
	}
	if reg == nil {
		return nil, procfs.ID{}, errUnrecognized
	}
	return reg, id, nil
}

// admitted returns the job that has admitted the JVM, or nil.
func (h *Host) admitted(id procfs.ID) *Registration {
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

// adopt admits a JVM that got the agent before its job started, or that no list
// contains yet. Procfs, not the export, names its application. It returns nil when
// no job collects from this application.
func (h *Host) adopt(id procfs.ID, account uint32) *Registration {
	begin := h.sys.Now()
	p, err := jvm.Inspect(h.sys.ProcDir, id.PID)
	if err != nil || p == nil || p.ID != id || !mayExport(*p) {
		return nil
	}
	h.mu.Lock()
	reg, waiting := h.collector(p.Application), h.unproven[account]
	h.mu.Unlock()
	if reg == nil || !waiting.over(begin) {
		return nil
	}
	proven := h.hasAgent(id)
	end := h.sys.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if !proven {
		// The process decides how many threads that has read.
		maps.DeleteFunc(h.unproven, func(_ uint32, p pause) bool { return p.over(begin) })
		waiting.start(begin, end)
		h.unproven[account] = waiting
		return nil
	}
	// The job may have changed meanwhile.
	reg = h.collector(p.Application)
	if reg == nil {
		return nil
	}
	reg.ingress.Admit(id.String(), p.Application.Name)
	h.adopted[id] = struct{}{}
	t := h.targets[id]
	if t != nil {
		t.agent = jvm.Agent{Running: true}
	}
	if t == nil || t.Application != p.Application {
		// Only a list tells the charts of this JVM.
		h.requestList()
	}
	return reg
}

// mayExport reports whether nothing but its age speaks against the JVM.
func mayExport(p jvm.Process) bool { return p.Eligible || p.Reason == jvm.ReasonStarting }

// hasAgent reports whether a JVM can export. Both ways to load the agent leave its
// thread. The marker is there first, and also when the thread has a problem.
func (h *Host) hasAgent(id procfs.ID) bool {
	marked, _ := marker.Exists(h.sys.MarkerDir, id)
	return marked || jvm.ReadAgent(h.sys.ProcDir, id.PID).Running
}

// readBody returns the HTTP status to reply with when it refuses the request.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, int, error) {
	if r.Header.Get("Content-Type") != contentTypeProtobuf {
		return nil, http.StatusUnsupportedMediaType, errors.New("protobuf required")
	}
	if encoding := r.Header.Get("Content-Encoding"); encoding != "" && encoding != "gzip" {
		return nil, http.StatusUnsupportedMediaType, errors.New("unsupported encoding")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxExportSize))
	if err != nil {
		return nil, http.StatusBadRequest, errors.New("invalid or oversized payload")
	}
	return body, http.StatusOK, nil
}

// ingestBody decodes and stores an export, or returns the HTTP status to reply with.
// An export can take many times its size in memory, so only a few are decoded at the
// same time. The body is complete, so no sender can hold a place.
func (reg *Registration) ingestBody(
	r *http.Request,
	id procfs.ID,
	body []byte,
) (*collectorv1.ExportMetricsServiceResponse, int, error) {
	reg.host.decoding <- struct{}{}
	defer func() { <-reg.host.decoding }()
	export, err := decodeExport(body, r.Header.Get("Content-Encoding") == "gzip")
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	response, ok := reg.ingestExport(r, id, export)
	if !ok {
		return nil, http.StatusForbidden, errors.New("Java process no longer monitored")
	}
	return response, http.StatusOK, nil
}

func decodeExport(data []byte, compressed bool) (*collectorv1.ExportMetricsServiceRequest, error) {
	if compressed {
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, errors.New("invalid gzip")
		}
		defer gz.Close()
		// Bound both compressed and decompressed exports before protobuf decoding.
		data, err = io.ReadAll(io.LimitReader(gz, maxExportSize+1))
		if err != nil || len(data) > maxExportSize {
			return nil, errors.New("invalid or oversized payload")
		}
	}
	export := new(collectorv1.ExportMetricsServiceRequest)
	if err := proto.Unmarshal(data, export); err != nil {
		return nil, errors.New("invalid protobuf")
	}
	return export, nil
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
