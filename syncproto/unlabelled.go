package syncproto

// Unlabelled is name without the label of a conflict.
func Unlabelled(name string) string {
	stem, ext := splitName(name)
	return conflictLabel.ReplaceAllString(stem, "") + ext
}
