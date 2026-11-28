package syntax

// MaskOutside returns src with every byte outside [start, end) replaced by a
// space, except newlines and tabs. The result keeps the byte offsets and line
// numbers of src, so a fragment such as the query of a FOR ... IN loop can be
// parsed and analyzed on its own while its parse locations and error
// positions still refer to src. Columns also match, except on the first line
// of the fragment when a multi-byte character precedes it there.
func MaskOutside(src string, start, end int) string {
	start = max(0, min(start, len(src)))
	end = max(start, min(end, len(src)))

	out := []byte(src)
	for i := range out {
		if i >= start && i < end {
			continue
		}

		switch out[i] {
		case '\n', '\r', '\t':
		default:
			out[i] = ' '
		}
	}

	return string(out)
}
