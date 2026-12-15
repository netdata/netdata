// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import "strings"

type smartAttributeIdentity struct {
	baseName string
	name     string
}

// smartAttributeIdentities maps a SMART attribute ID to the name that its
// chart context and dimension use.
type smartAttributeIdentities map[string]smartAttributeIdentity

// newSmartAttributeIdentities names each chartable attribute after its
// cleaned name, appending the attribute ID when several attributes share it.
func newSmartAttributeIdentities(attrs []*smartAttribute) smartAttributeIdentities {
	groups := make(map[string]int)
	for _, attr := range attrs {
		if !isSmartAttrChartable(attr) {
			continue
		}
		baseName := cleanAttributeName(attr.name())
		groups[baseName]++
	}

	identities := make(smartAttributeIdentities)
	for _, attr := range attrs {
		if !isSmartAttrChartable(attr) {
			continue
		}
		baseName := cleanAttributeName(attr.name())
		name := baseName
		if groups[baseName] > 1 {
			name = disambiguateSmartAttributeName(baseName, attr.id())
		}
		identities[attr.id()] = smartAttributeIdentity{baseName: baseName, name: name}
	}
	return identities
}

func disambiguateSmartAttributeName(baseName, id string) string {
	return baseName + "_id_" + cleanAttributeName(id)
}

func isSmartAttrChartable(attr *smartAttribute) bool {
	return attr.id() != "" &&
		attr.name() != "" &&
		!strings.HasPrefix(attr.name(), "Unknown") &&
		!strings.HasPrefix(attr.name(), "Not_In_Use")
}

var attrNameReplacer = strings.NewReplacer("/", "_")

func cleanAttributeName(attrName string) string {
	attrName, _ = replaceIDWhitespace(attrNameReplacer.Replace(attrName))
	return strings.ToLower(attrName)
}
