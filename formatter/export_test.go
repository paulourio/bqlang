package formatter

// FormatWithIndentMinRun formats input with indent markers for runs of at
// least minRun spaces (see indent.go).
func FormatWithIndentMinRun(f *SQLFormatter, input string, minRun int) (string, error) {
	return f.format(input, minRun)
}
