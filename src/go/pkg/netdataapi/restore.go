// SPDX-License-Identifier: GPL-3.0-or-later

package netdataapi

import "fmt"

// TryCONFIGRESTORE asks the live template to reconsider a previously
// conflicting saved child. It neither publishes the child nor grants execution.
func (a *API) TryCONFIGRESTORE(id, templateGeneration string, revision uint64) error {
	if !ValidBareProtocolField(id) || !ValidRestoreGeneration(templateGeneration) || revision == 0 {
		return fmt.Errorf("netdataapi: invalid CONFIG restore request")
	}
	_, err := fmt.Fprintf(a, "CONFIG %s restore-v1 %s %d\n\n", id, templateGeneration, revision)
	return err
}
