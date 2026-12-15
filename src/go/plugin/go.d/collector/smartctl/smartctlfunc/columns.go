// SPDX-License-Identifier: GPL-3.0-or-later

package smartctlfunc

import "github.com/netdata/netdata/go/plugins/pkg/funcapi"

func keyColumn(help string) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      "Key",
		Tooltip:   help,
		Type:      funcapi.FieldTypeString,
		UniqueKey: true,
	}
}

func textColumn(name, help string, visible bool) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:     name,
		Tooltip:  help,
		Type:     funcapi.FieldTypeString,
		Visible:  visible,
		Sortable: true,
		Filter:   funcapi.FieldFilterMultiselect,
	}
}

func numberColumn(name, help, units string, visible bool) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      name,
		Tooltip:   help,
		Type:      funcapi.FieldTypeInteger,
		Units:     units,
		Visible:   visible,
		Sortable:  true,
		Filter:    funcapi.FieldFilterRange,
		Transform: funcapi.FieldTransformNumber,
	}
}

func durationColumn(name, help string, visible bool) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      name,
		Tooltip:   help,
		Type:      funcapi.FieldTypeDuration,
		Units:     "seconds",
		Visible:   visible,
		Sortable:  true,
		Filter:    funcapi.FieldFilterRange,
		Transform: funcapi.FieldTransformDuration,
	}
}

func timestampColumn(name, help string, visible bool) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      name,
		Tooltip:   help,
		Type:      funcapi.FieldTypeTimestamp,
		Visible:   visible,
		Sortable:  true,
		Transform: funcapi.FieldTransformDatetime,
	}
}

// rowOptionsColumn declares the trailing per-row severity value. ColumnMeta
// cannot express dummy columns, so it is built directly.
func rowOptionsColumn(index int) map[string]any {
	return funcapi.Column{
		Index:         index,
		Name:          "rowOptions",
		Type:          funcapi.FieldTypeNone,
		Visualization: funcapi.FieldVisualRowOptions,
		Dummy:         true,
	}.BuildColumn()
}

// text returns a cell value; an empty string renders blank.
func text(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// number returns a cell value; nil renders blank.
func number(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}
