package config

import (
	"errors"
	"fmt"
)

// formatChoice says what the two formats are, for a destination that has to
// pick one.
const formatChoice = `format = "mirror" keeps a folder tree you can open like any folder, readable to whoever can read the destination, and format = "encrypted" stores encrypted, packed files that only squirrel opens, with your key file`

// settingRefusal refuses one setting of a destination and says what to write
// instead. It reads as <setting>: <what to write instead>.
type settingRefusal struct{ setting, instead string }

func (r settingRefusal) Error() string { return r.setting + ": " + r.instead }

// resolveFormat reads the `format` key, which every destination but a kopia
// repository has to state.
func resolveFormat(raw map[string]any, typ string) (string, error) {
	if err := refuseLayoutAndEncrypted(raw, typ); err != nil {
		return "", err
	}
	format, err := optionalString(raw, "format")
	if err != nil {
		return "", err
	}
	switch {
	case typ == "kopia" && format != "":
		return "", errors.New(`format does not apply to type "kopia", whose repositories have kopia's own`)
	case typ == "kopia":
		return "", nil
	case format == "":
		return "", settingRefusal{"format", "write one: " + formatChoice + olderConfigAdvice}
	case format != FormatMirror && format != FormatEncrypted:
		return "", fmt.Errorf("unknown format %q: %s", format, formatChoice)
	}
	return format, nil
}

// refuseLayoutAndEncrypted refuses `layout` and `encrypted`, which `format`
// replaces, with what to write instead of what they say.
func refuseLayoutAndEncrypted(raw map[string]any, typ string) error {
	layout, hasLayout := raw["layout"]
	encrypted, hasEncrypted := raw["encrypted"]
	if !hasLayout && !hasEncrypted {
		return nil
	}
	setting := "layout"
	if !hasLayout {
		setting = "encrypted"
	}
	return settingRefusal{setting, insteadOfLayoutAndEncrypted(typ, layout, encrypted)}
}

// insteadOfLayoutAndEncrypted is what to write instead of the values of
// `layout` and `encrypted`, nil for a key that is absent.
func insteadOfLayoutAndEncrypted(typ string, layout, encrypted any) string {
	switch {
	case typ == "kopia":
		return "delete it: a kopia destination takes no layout, encrypted or format"
	case layout == "content-addressed":
		return `the content-addressed layout is gone, so declare a new destination with format = "encrypted" and a new root` + seeUpgradingGuide
	case layout == "packed" && encrypted == true:
		return `write format = "encrypted" in place of layout = "packed" and encrypted = true`
	case layout == "packed":
		return `the packed format without encryption is gone, so bring back what you offloaded here with the older squirrel, then declare a new destination with a new root and format = "encrypted" or format = "mirror"` + seeUpgradingGuide
	case encrypted == true:
		return `write format = "encrypted" in place of layout and encrypted`
	case (layout == "mirror" || layout == nil) && (encrypted == false || encrypted == nil):
		return `write format = "mirror" in place of layout and encrypted`
	}
	return "write format in place of layout and encrypted: " + formatChoice
}
