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
}

// Match reports that both hold the same keys and name files by the same one.
func (c Comparison) Match() bool {
	return len(c.KitLacks) == 0 && len(c.KeyFileLacks) == 0 && c.KeyFileFirst == c.KitFirst
}

// Compare compares a key file with a recovery kit, both ways.
func Compare(keyFile, kit *File) Comparison {
	inFile, inKit := keyFile.Fingerprints(), kit.Fingerprints()
	c := Comparison{
		KitLacks:     without(inFile, inKit),
		KeyFileLacks: without(inKit, inFile),
	}
	if inFile[0] != inKit[0] {
		c.KeyFileFirst, c.KitFirst = inFile[0], inKit[0]
	}
	return c
}

// without returns the elements of all that are not in held.
func without(all, held []string) []string {
	var missing []string
	for _, fingerprint := range all {
		if !slices.Contains(held, fingerprint) {
			missing = append(missing, fingerprint)
		}
	}
	return missing
}
