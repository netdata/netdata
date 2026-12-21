// SPDX-License-Identifier: GPL-3.0-or-later

package boinc

import (
	"encoding/xml"
)

// https://github.com/BOINC/boinc/wiki/GuiRpcProtocol

type boincRequest struct {
	XMLName    xml.Name                `xml:"boinc_gui_rpc_request"`
	Auth1      *struct{}               `xml:"auth1"`
	Auth2      *boincRequestAuthNonce  `xml:"auth2"`
	GetResults *boincRequestGetResults `xml:"get_results"`
}

type (
	boincRequestAuthNonce struct {
		Hash string `xml:"nonce_hash"`
	}
	boincRequestGetResults struct {
		ActiveOnly int `xml:"active_only"`
	}
)

type boincReply struct {
	XMLName      xml.Name           `xml:"boinc_gui_rpc_reply"`
	Error        *string            `xml:"error"`
	BadRequest   *struct{}          `xml:"bad_request"`
	Authorized   *struct{}          `xml:"authorized"`
	Unauthorized *struct{}          `xml:"unauthorized"`
	Nonce        *string            `xml:"nonce"`
	Results      []boincReplyResult `xml:"results>result"`
}

type (
	boincReplyResult struct {
		State      int                         `xml:"state"`
		ActiveTask *boincReplyResultActiveTask `xml:"active_task"`
	}
	boincReplyResultActiveTask struct {
		ActiveTaskState int `xml:"active_task_state"`
		SchedulerState  int `xml:"scheduler_state"`
	}
)

var resultStates = [...]string{
	// https://github.com/BOINC/boinc/blob/a3b79635d87423c972125efa318e4e880ad698dd/html/inc/common_defs.inc#L75
	0: "new",
	1: "downloading",
	2: "downloaded",
	3: "compute_error",
	4: "uploading",
	5: "uploaded",
	6: "aborted",
	7: "upload_failed",
}

// Only the active task states charted by the collector have names.
var activeTaskStates = [...]string{
	// https://github.com/BOINC/boinc/blob/a3b79635d87423c972125efa318e4e880ad698dd/lib/common_defs.h#L227
	0:  "uninitialized",
	1:  "executing",
	5:  "abort_pending",
	8:  "quit_pending",
	9:  "suspended",
	10: "copy_pending",
}

var schedulerStates = [...]string{
	// https://github.com/BOINC/boinc/blob/a3b79635d87423c972125efa318e4e880ad698dd/lib/common_defs.h#L56
	0: "uninitialized",
	1: "preempted",
	2: "scheduled",
}
