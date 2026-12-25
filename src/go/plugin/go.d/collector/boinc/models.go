// SPDX-License-Identifier: GPL-3.0-or-later

package boinc

import (
	"encoding/xml"
)

// GUI RPC request and reply bodies: https://github.com/BOINC/boinc/wiki/GuiRpcProtocol

type rpcRequest struct {
	XMLName    xml.Name           `xml:"boinc_gui_rpc_request"`
	Auth1      *struct{}          `xml:"auth1"`
	Auth2      *auth2Request      `xml:"auth2"`
	GetResults *getResultsRequest `xml:"get_results"`
}

type auth2Request struct {
	NonceHash string `xml:"nonce_hash"`
}

type getResultsRequest struct {
	// Zero requests every task, not only the active ones.
	ActiveOnly int `xml:"active_only"`
}

type rpcReply struct {
	XMLName      xml.Name     `xml:"boinc_gui_rpc_reply"`
	Error        *string      `xml:"error"`
	BadRequest   *struct{}    `xml:"bad_request"`
	Authorized   *struct{}    `xml:"authorized"`
	Unauthorized *struct{}    `xml:"unauthorized"`
	Nonce        *string      `xml:"nonce"`
	Results      []taskResult `xml:"results>result"`
}

// taskResult is one task, a "result" in BOINC terms.
type taskResult struct {
	State int `xml:"state"`
	// ActiveTask is set while the task has been started and has not finished.
	ActiveTask *activeTask `xml:"active_task"`
}

type activeTask struct {
	ActiveTaskState int `xml:"active_task_state"`
	SchedulerState  int `xml:"scheduler_state"`
}

// The state codes come from
// https://github.com/BOINC/boinc/blob/a3b79635d87423c972125efa318e4e880ad698dd/lib/common_defs.h

var resultStates = [...]string{
	// RESULT_* (L198)
	0: "new",
	1: "downloading",
	2: "downloaded",
	3: "compute_error",
	4: "uploading",
	5: "uploaded",
	6: "aborted",
	7: "upload_failed",
}

// Only the charted codes have names. The others are states in which the task process has exited.
var activeTaskStates = [...]string{
	// PROCESS_* (L227)
	0:  "uninitialized",
	1:  "executing",
	5:  "abort_pending",
	8:  "quit_pending",
	9:  "suspended",
	10: "copy_pending",
}

var schedulerStates = [...]string{
	// CPU_SCHED_* (L56)
	0: "uninitialized",
	1: "preempted",
	2: "scheduled",
}
