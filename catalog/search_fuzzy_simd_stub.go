//go:build !goexperiment.simd || (!amd64 && !arm64)

package catalog

func (m *fuzzyMatcher) tierASCIISIMD(name string, firstPos int) (int16, bool) {
	return m.tierASCIIScalar(name, firstPos)
}
