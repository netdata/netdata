// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns_recursor

// itemTypeSingleValue is the type of the items with one value. The other type holds a list.
const itemTypeSingleValue = "StatisticItem"

// statisticItem is one item of the statistics response
// (https://doc.powerdns.com/recursor/common/api/statisticitem.html).
type statisticItem struct {
	Name string `json:"name"`
	Type string `json:"type"`
	// Value is a number in a string, or a list, depending on Type.
	Value any `json:"value"`
}
