package keys

import "slices"

// Comparison is how a key file and a kit differ, by key fingerprint.
type Comparison struct {
	// KitLacks are the keys of the key file that the kit does not hold.
	KitLacks []string
	// FileLacks are the keys of the kit that the key file does not hold.
	FileLacks []string
	// FileFirst and KitFirst are the first key of each, set when they differ.
	FileFirst, KitFirst string
}

// Match reports that both hold the same keys and name files by the same one.
func (c Comparison) Match() bool {
	return len(c.KitLacks) == 0 && len(c.FileLacks) == 0 && c.FileFirst == c.KitFirst
}

// Compare compares a key file with a recovery kit, both ways.
func Compare(file, kit *File) Comparison {
	inFile, inKit := file.Fingerprints(), kit.Fingerprints()
	c := Comparison{
		KitLacks:  without(inFile, inKit),
		FileLacks: without(inKit, inFile),
	}
	if inFile[0] != inKit[0] {
		c.FileFirst, c.KitFirst = inFile[0], inKit[0]
	}
	return c
}

// without returns the elements of all that are not in held.
func without(all, held []string) []string {
	var missing []string
	for _, print := range all {
		if !slices.Contains(held, print) {
			missing = append(missing, print)
		}
	}
	return missing
}
