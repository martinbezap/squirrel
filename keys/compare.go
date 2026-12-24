package keys

import "slices"

// Comparison is how a key file and a kit differ, by key fingerprint.
type Comparison struct {
	// KitLacks are the keys of the key file that the kit does not hold.
	KitLacks []string
	// KeyFileLacks are the keys of the kit that the key file does not hold.
	KeyFileLacks []string
	// KeyFileFirst and KitFirst are the first key of each, set when they differ.
	KeyFileFirst, KitFirst string
	// KeyFileLast and KitLast are the last key of each, set when they differ.
	KeyFileLast, KitLast string
}

// Match reports that both hold the same keys, name files by the same one and
// encrypt to the same one.
func (c Comparison) Match() bool {
	return len(c.KitLacks) == 0 && len(c.KeyFileLacks) == 0 &&
		c.KeyFileFirst == c.KitFirst && c.KeyFileLast == c.KitLast
}

// Compare compares a key file with a recovery kit, both ways.
func Compare(keyFile, kit *File) Comparison {
	inFile, inKit := keyFile.Fingerprints(), kit.Fingerprints()
	c := Comparison{
		KitLacks:     Lacking(inFile, inKit),
		KeyFileLacks: Lacking(inKit, inFile),
	}
	if inFile[0] != inKit[0] {
		c.KeyFileFirst, c.KitFirst = inFile[0], inKit[0]
	}
	if last, kitLast := inFile[len(inFile)-1], inKit[len(inKit)-1]; last != kitLast {
		c.KeyFileLast, c.KitLast = last, kitLast
	}
	return c
}

// Lacking returns the fingerprints of all that are not among held.
func Lacking(all, held []string) []string {
	var missing []string
	for _, fingerprint := range all {
		if !slices.Contains(held, fingerprint) {
			missing = append(missing, fingerprint)
		}
	}
	return missing
}
