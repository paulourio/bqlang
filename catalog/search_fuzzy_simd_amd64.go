//go:build goexperiment.simd && amd64

package catalog

import "simd/archsimd"

var (
	fuzzyUseAVX2 = archsimd.X86.AVX2()
	avx2Lane0One = [16]int16{1}
)

func (m *fuzzyMatcher) tierASCIISIMD(name string, firstPos int) (int16, bool) {
	n := len(m.asciiTerm)
	if n < 2 || n > maxFuzzyRunes || firstPos < 0 || firstPos >= len(name) {
		return 0, false
	}
	if !fuzzyUseAVX2 || n < 4 {
		return m.tierASCIIScalar(name, firstPos)
	}

	switch {
	case n <= 16:
		return m.tierASCIIAVX2x16(name, firstPos, n)
	case n <= 32:
		return m.tierASCIIAVX2x32(name, firstPos, n)
	default:
		return m.tierASCIIAVX2x64(name, firstPos, n)
	}
}

func shiftRight1AVX2(cur, prev archsimd.Int16x16) archsimd.Int16x16 {
	y := cur.ConcatPermute128Scalars(3, 0, prev).ToBits().ReshapeToUint8s()

	return cur.ToBits().ReshapeToUint8s().ConcatShiftBytesRightGrouped(y, 14).ReshapeToUint16s().BitsToInt16()
}

func stepAVX2Head(
	term, best, end, vLower, add1, add4 archsimd.Int16x16,
	lane0Mask archsimd.Mask16x16,
) (archsimd.Int16x16, archsimd.Int16x16) {
	var zero archsimd.Int16x16
	prevBest := shiftRight1AVX2(best, zero)
	prevEnd := shiftRight1AVX2(end, zero)
	matchMask := term.Equal(vLower)
	cand1 := prevBest.Add(add1).Masked(prevBest.Greater(zero).Or(lane0Mask))
	cand2 := prevEnd.Add(add4).Masked(prevEnd.Greater(zero))
	nextEnd := cand1.Max(cand2).Masked(matchMask)

	return best.Max(nextEnd), nextEnd
}

func stepAVX2Tail(
	term, best, end, prevChunkBest, prevChunkEnd, vLower, add1, add4 archsimd.Int16x16,
) (archsimd.Int16x16, archsimd.Int16x16) {
	var zero archsimd.Int16x16
	prevBest := shiftRight1AVX2(best, prevChunkBest)
	prevEnd := shiftRight1AVX2(end, prevChunkEnd)
	matchMask := term.Equal(vLower)
	cand1 := prevBest.Add(add1).Masked(prevBest.Greater(zero))
	cand2 := prevEnd.Add(add4).Masked(prevEnd.Greater(zero))
	nextEnd := cand1.Max(cand2).Masked(matchMask)

	return best.Max(nextEnd), nextEnd
}

// Clear the upper vector lanes before returning to scalar code, including
// when a non-ASCII suffix forces the rune fallback in the middle of a scan.
func (m *fuzzyMatcher) tierASCIIAVX2x16(name string, firstPos, n int) (int16, bool) {
	term0 := archsimd.LoadInt16x16Array((*[16]int16)(m.asciiTerm16[:16]))
	var zero, b0, e0 archsimd.Int16x16
	lane0Mask := archsimd.LoadInt16x16Array(&avx2Lane0One).Greater(zero)

	var previous byte
	if firstPos > 0 {
		previous = name[firstPos-1]
	}
	for k := firstPos; k < len(name); k++ {
		ch := name[k]
		if ch >= asciiRuneSelf {
			archsimd.ClearAVXUpperBits()
			return m.tierRune(name)
		}
		vLower := archsimd.BroadcastInt16x16(int16(asciiLowerByte(ch)))
		bonus := asciiBoundaryBonus(previous, ch)
		add1 := archsimd.BroadcastInt16x16(1 + bonus)
		add4 := archsimd.BroadcastInt16x16(4 + bonus)
		b0, e0 = stepAVX2Head(term0, b0, e0, vLower, add1, add4, lane0Mask)
		previous = ch
	}

	var out [16]int16
	b0.StoreArray(&out)
	archsimd.ClearAVXUpperBits()

	return ordinarySearchTiers + maxFuzzyRunes*maxFuzzyRuneScore - out[(n-1)&15], true
}

func (m *fuzzyMatcher) tierASCIIAVX2x32(name string, firstPos, n int) (int16, bool) {
	term0 := archsimd.LoadInt16x16Array((*[16]int16)(m.asciiTerm16[:16]))
	term1 := archsimd.LoadInt16x16Array((*[16]int16)(m.asciiTerm16[16:32]))
	var zero, b0, b1, e0, e1 archsimd.Int16x16
	lane0Mask := archsimd.LoadInt16x16Array(&avx2Lane0One).Greater(zero)

	var previous byte
	if firstPos > 0 {
		previous = name[firstPos-1]
	}
	for k := firstPos; k < len(name); k++ {
		ch := name[k]
		if ch >= asciiRuneSelf {
			archsimd.ClearAVXUpperBits()
			return m.tierRune(name)
		}
		vLower := archsimd.BroadcastInt16x16(int16(asciiLowerByte(ch)))
		bonus := asciiBoundaryBonus(previous, ch)
		add1 := archsimd.BroadcastInt16x16(1 + bonus)
		add4 := archsimd.BroadcastInt16x16(4 + bonus)
		nb0, ne0 := stepAVX2Head(term0, b0, e0, vLower, add1, add4, lane0Mask)
		b1, e1 = stepAVX2Tail(term1, b1, e1, b0, e0, vLower, add1, add4)
		b0, e0 = nb0, ne0
		previous = ch
	}

	var out [16]int16
	b1.StoreArray(&out)
	archsimd.ClearAVXUpperBits()

	return ordinarySearchTiers + maxFuzzyRunes*maxFuzzyRuneScore - out[(n-1)&15], true
}

func (m *fuzzyMatcher) tierASCIIAVX2x64(name string, firstPos, n int) (int16, bool) {
	// Keep this check off the common path for terms of 32 bytes or fewer.
	if n <= 48 {
		return m.tierASCIIAVX2x48(name, firstPos, n)
	}

	term0 := archsimd.LoadInt16x16Array((*[16]int16)(m.asciiTerm16[:16]))
	term1 := archsimd.LoadInt16x16Array((*[16]int16)(m.asciiTerm16[16:32]))
	term2 := archsimd.LoadInt16x16Array((*[16]int16)(m.asciiTerm16[32:48]))
	term3 := archsimd.LoadInt16x16Array((*[16]int16)(m.asciiTerm16[48:64]))
	var zero, b0, b1, b2, b3, e0, e1, e2, e3 archsimd.Int16x16
	lane0Mask := archsimd.LoadInt16x16Array(&avx2Lane0One).Greater(zero)

	var previous byte
	if firstPos > 0 {
		previous = name[firstPos-1]
	}
	for k := firstPos; k < len(name); k++ {
		ch := name[k]
		if ch >= asciiRuneSelf {
			archsimd.ClearAVXUpperBits()
			return m.tierRune(name)
		}
		vLower := archsimd.BroadcastInt16x16(int16(asciiLowerByte(ch)))
		bonus := asciiBoundaryBonus(previous, ch)
		add1 := archsimd.BroadcastInt16x16(1 + bonus)
		add4 := archsimd.BroadcastInt16x16(4 + bonus)
		nb0, ne0 := stepAVX2Head(term0, b0, e0, vLower, add1, add4, lane0Mask)
		nb1, ne1 := stepAVX2Tail(term1, b1, e1, b0, e0, vLower, add1, add4)
		nb2, ne2 := stepAVX2Tail(term2, b2, e2, b1, e1, vLower, add1, add4)
		b3, e3 = stepAVX2Tail(term3, b3, e3, b2, e2, vLower, add1, add4)
		b0, b1, b2 = nb0, nb1, nb2
		e0, e1, e2 = ne0, ne1, ne2
		previous = ch
	}

	var out [16]int16
	b3.StoreArray(&out)
	archsimd.ClearAVXUpperBits()

	return ordinarySearchTiers + maxFuzzyRunes*maxFuzzyRuneScore - out[(n-1)&15], true
}

// Three vectors cover terms of 33 to 48 bytes. Update the highest lanes
// first so each chunk reads the previous character's scores.
func (m *fuzzyMatcher) tierASCIIAVX2x48(name string, firstPos, n int) (int16, bool) {
	term0 := archsimd.LoadInt16x16Array((*[16]int16)(m.asciiTerm16[:16]))
	term1 := archsimd.LoadInt16x16Array((*[16]int16)(m.asciiTerm16[16:32]))
	term2 := archsimd.LoadInt16x16Array((*[16]int16)(m.asciiTerm16[32:48]))
	var zero, b0, b1, b2, e0, e1, e2 archsimd.Int16x16
	lane0Mask := archsimd.LoadInt16x16Array(&avx2Lane0One).Greater(zero)

	var previous byte
	if firstPos > 0 {
		previous = name[firstPos-1]
	}
	for k := firstPos; k < len(name); k++ {
		ch := name[k]
		if ch >= asciiRuneSelf {
			archsimd.ClearAVXUpperBits()
			return m.tierRune(name)
		}
		vLower := archsimd.BroadcastInt16x16(int16(asciiLowerByte(ch)))
		bonus := asciiBoundaryBonus(previous, ch)
		add1 := archsimd.BroadcastInt16x16(1 + bonus)
		add4 := archsimd.BroadcastInt16x16(4 + bonus)

		b2, e2 = stepAVX2Tail(term2, b2, e2, b1, e1, vLower, add1, add4)
		b1, e1 = stepAVX2Tail(term1, b1, e1, b0, e0, vLower, add1, add4)
		b0, e0 = stepAVX2Head(term0, b0, e0, vLower, add1, add4, lane0Mask)
		previous = ch
	}

	var out [16]int16
	b2.StoreArray(&out)
	archsimd.ClearAVXUpperBits()

	return ordinarySearchTiers + maxFuzzyRunes*maxFuzzyRuneScore - out[(n-1)&15], true
}
