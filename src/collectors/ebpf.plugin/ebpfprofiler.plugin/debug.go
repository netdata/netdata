// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"errors"
	"expvar"
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"time"
)

// Counters of the plugin, served as JSON at /debug/vars by the debug listener.
var (
	statSamplesIn  = expvar.NewInt("samples_in")  // samples received from the engine
	statSamplesOut = expvar.NewInt("samples_out") // samples exported, after the merge
	statBatches    = expvar.NewInt("batches")
)

// checkLoopback accepts only an address of the loopback interface, as IP:port.
func checkLoopback(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return errors.New("the host must be a loopback IP address")
	}
	return nil
}

// startDebugListener serves the Go runtime profiles (/debug/pprof/) and the
// plugin counters (/debug/vars) for a developer who measures the plugin.
func startDebugListener(address string, sym *symbolizer) error {
	expvar.Publish("symbol_tables", expvar.Func(sym.stats))
	if err := checkLoopback(address); err != nil {
		return fmt.Errorf("%q: %w", address, err)
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.Handle("/debug/vars", expvar.Handler())
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	return nil
}
