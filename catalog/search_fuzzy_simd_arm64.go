//go:build goexperiment.simd && arm64

package catalog

import "simd/archsimd"

var neonLane0One = [8]int16{1}

func (m *fuzzyMatcher) tierASCIISIMD(name string, firstPos int) (int16, bool) {
	n := len(m.asciiTerm)
	if n < 2 || n > maxFuzzyRunes || firstPos < 0 || firstPos >= len(name) {
		return 0, false
	}
	if n < 4 {
		return m.tierASCIIScalar(name, firstPos)
	}

	switch {
	case n <= 8:
		return m.tierASCIINEONx8(name, firstPos, n)
	case n <= 16:
		return m.tierASCIINEONx16(name, firstPos, n)
	case n <= 32:
		return m.tierASCIINEONx32(name, firstPos, n)
	default:
		return m.tierASCIINEONx64(name, firstPos, n)
	}
}

func shiftRight1NEON(cur, prev archsimd.Int16x8) archsimd.Int16x8 {
	c := cur.ToBits().ReshapeToUint8s()
	p := prev.ToBits().ReshapeToUint8s()

	return c.ConcatShiftBytesRight(p, 14).ReshapeToUint16s().BitsToInt16()
}

func stepNEONHead(
	term, best, end, vLower, add1, add4 archsimd.Int16x8,
	lane0Mask archsimd.Mask16x8,
) (archsimd.Int16x8, archsimd.Int16x8) {
	var zero archsimd.Int16x8
	prevBest := shiftRight1NEON(best, zero)
	prevEnd := shiftRight1NEON(end, zero)
	matchMask := term.Equal(vLower)
	cand1 := prevBest.Add(add1).Masked(prevBest.Greater(zero).Or(lane0Mask))
	cand2 := prevEnd.Add(add4).Masked(prevEnd.Greater(zero))
	nextEnd := cand1.Max(cand2).Masked(matchMask)

	return best.Max(nextEnd), nextEnd
}

func stepNEONTail(
	term, best, end, prevChunkBest, prevChunkEnd, vLower, add1, add4 archsimd.Int16x8,
) (archsimd.Int16x8, archsimd.Int16x8) {
	var zero archsimd.Int16x8
	prevBest := shiftRight1NEON(best, prevChunkBest)
	prevEnd := shiftRight1NEON(end, prevChunkEnd)
	matchMask := term.Equal(vLower)
	cand1 := prevBest.Add(add1).Masked(prevBest.Greater(zero))
	cand2 := prevEnd.Add(add4).Masked(prevEnd.Greater(zero))
	nextEnd := cand1.Max(cand2).Masked(matchMask)

	return best.Max(nextEnd), nextEnd
}

func (m *fuzzyMatcher) tierASCIINEONx8(name string, firstPos, n int) (int16, bool) {
	term0 := archsimd.LoadInt16x8Array((*[8]int16)(m.asciiTerm16[:8]))
	var zero, b0, e0 archsimd.Int16x8
	lane0Mask := archsimd.LoadInt16x8Array(&neonLane0One).Greater(zero)

	var previous byte
	if firstPos > 0 {
		previous = name[firstPos-1]
	}
	for k := firstPos; k < len(name); k++ {
		ch := name[k]
		if ch >= asciiRuneSelf {
			return m.tierRune(name)
		}
		vLower := archsimd.BroadcastInt16x8(int16(asciiLowerByte(ch)))
		bonus := asciiBoundaryBonus(previous, ch)
		add1 := archsimd.BroadcastInt16x8(1 + bonus)
		add4 := archsimd.BroadcastInt16x8(4 + bonus)
		b0, e0 = stepNEONHead(term0, b0, e0, vLower, add1, add4, lane0Mask)
		previous = ch
	}

	var out [8]int16
	b0.StoreArray(&out)

	return ordinarySearchTiers + maxFuzzyRunes*maxFuzzyRuneScore - out[(n-1)&7], true
}

func (m *fuzzyMatcher) tierASCIINEONx16(name string, firstPos, n int) (int16, bool) {
	term0 := archsimd.LoadInt16x8Array((*[8]int16)(m.asciiTerm16[:8]))
	term1 := archsimd.LoadInt16x8Array((*[8]int16)(m.asciiTerm16[8:16]))
	var zero, b0, b1, e0, e1 archsimd.Int16x8
	lane0Mask := archsimd.LoadInt16x8Array(&neonLane0One).Greater(zero)

	var previous byte
	if firstPos > 0 {
		previous = name[firstPos-1]
	}
	for k := firstPos; k < len(name); k++ {
		ch := name[k]
		if ch >= asciiRuneSelf {
			return m.tierRune(name)
		}
		vLower := archsimd.BroadcastInt16x8(int16(asciiLowerByte(ch)))
		bonus := asciiBoundaryBonus(previous, ch)
		add1 := archsimd.BroadcastInt16x8(1 + bonus)
		add4 := archsimd.BroadcastInt16x8(4 + bonus)
		nb0, ne0 := stepNEONHead(term0, b0, e0, vLower, add1, add4, lane0Mask)
		b1, e1 = stepNEONTail(term1, b1, e1, b0, e0, vLower, add1, add4)
		b0, e0 = nb0, ne0
		previous = ch
	}

	var out [8]int16
	b1.StoreArray(&out)

	return ordinarySearchTiers + maxFuzzyRunes*maxFuzzyRuneScore - out[(n-1)&7], true
}

// Keep the active scores in named vectors so the compiler can allocate
// registers for them. Update the highest lanes first because each chunk
// reads its predecessor's scores from the previous character.
func (m *fuzzyMatcher) tierASCIINEONx32(name string, firstPos, n int) (int16, bool) {
	term0 := archsimd.LoadInt16x8Array((*[8]int16)(m.asciiTerm16[:8]))
	term1 := archsimd.LoadInt16x8Array((*[8]int16)(m.asciiTerm16[8:16]))
	term2 := archsimd.LoadInt16x8Array((*[8]int16)(m.asciiTerm16[16:24]))
	term3 := archsimd.LoadInt16x8Array((*[8]int16)(m.asciiTerm16[24:32]))
	var zero, b0, e0, b1, e1, b2, e2, b3, e3 archsimd.Int16x8
	lane0Mask := archsimd.LoadInt16x8Array(&neonLane0One).Greater(zero)

	var previous byte
	if firstPos > 0 {
		previous = name[firstPos-1]
	}
	for k := firstPos; k < len(name); k++ {
		ch := name[k]
		if ch >= asciiRuneSelf {
			return m.tierRune(name)
		}
		vLower := archsimd.BroadcastInt16x8(int16(asciiLowerByte(ch)))
		bonus := asciiBoundaryBonus(previous, ch)
		add1 := archsimd.BroadcastInt16x8(1 + bonus)
		add4 := archsimd.BroadcastInt16x8(4 + bonus)
		b3, e3 = stepNEONTail(term3, b3, e3, b2, e2, vLower, add1, add4)
		b2, e2 = stepNEONTail(term2, b2, e2, b1, e1, vLower, add1, add4)
		b1, e1 = stepNEONTail(term1, b1, e1, b0, e0, vLower, add1, add4)
		b0, e0 = stepNEONHead(term0, b0, e0, vLower, add1, add4, lane0Mask)
		previous = ch
	}

	var out [8]int16
	switch {
	case n <= 24:
		b2.StoreArray(&out)
	default:
		b3.StoreArray(&out)
	}

	return ordinarySearchTiers + maxFuzzyRunes*maxFuzzyRuneScore - out[(n-1)&7], true
}

func (m *fuzzyMatcher) tierASCIINEONx64(name string, firstPos, n int) (int16, bool) {
	term0 := archsimd.LoadInt16x8Array((*[8]int16)(m.asciiTerm16[:8]))
	term1 := archsimd.LoadInt16x8Array((*[8]int16)(m.asciiTerm16[8:16]))
	term2 := archsimd.LoadInt16x8Array((*[8]int16)(m.asciiTerm16[16:24]))
	term3 := archsimd.LoadInt16x8Array((*[8]int16)(m.asciiTerm16[24:32]))
	term4 := archsimd.LoadInt16x8Array((*[8]int16)(m.asciiTerm16[32:40]))
	term5 := archsimd.LoadInt16x8Array((*[8]int16)(m.asciiTerm16[40:48]))
	term6 := archsimd.LoadInt16x8Array((*[8]int16)(m.asciiTerm16[48:56]))
	term7 := archsimd.LoadInt16x8Array((*[8]int16)(m.asciiTerm16[56:64]))
	var zero, b0, e0, b1, e1, b2, e2, b3, e3, b4, e4, b5, e5, b6, e6, b7, e7 archsimd.Int16x8
	lane0Mask := archsimd.LoadInt16x8Array(&neonLane0One).Greater(zero)

	var previous byte
	if firstPos > 0 {
		previous = name[firstPos-1]
	}
	for k := firstPos; k < len(name); k++ {
		ch := name[k]
		if ch >= asciiRuneSelf {
			return m.tierRune(name)
		}
		vLower := archsimd.BroadcastInt16x8(int16(asciiLowerByte(ch)))
		bonus := asciiBoundaryBonus(previous, ch)
		add1 := archsimd.BroadcastInt16x8(1 + bonus)
		add4 := archsimd.BroadcastInt16x8(4 + bonus)
		b7, e7 = stepNEONTail(term7, b7, e7, b6, e6, vLower, add1, add4)
		b6, e6 = stepNEONTail(term6, b6, e6, b5, e5, vLower, add1, add4)
		b5, e5 = stepNEONTail(term5, b5, e5, b4, e4, vLower, add1, add4)
		b4, e4 = stepNEONTail(term4, b4, e4, b3, e3, vLower, add1, add4)
		b3, e3 = stepNEONTail(term3, b3, e3, b2, e2, vLower, add1, add4)
		b2, e2 = stepNEONTail(term2, b2, e2, b1, e1, vLower, add1, add4)
		b1, e1 = stepNEONTail(term1, b1, e1, b0, e0, vLower, add1, add4)
		b0, e0 = stepNEONHead(term0, b0, e0, vLower, add1, add4, lane0Mask)
		previous = ch
	}

	var out [8]int16
	switch {
	case n <= 40:
		b4.StoreArray(&out)
	case n <= 48:
		b5.StoreArray(&out)
	case n <= 56:
		b6.StoreArray(&out)
	default:
		b7.StoreArray(&out)
	}

	return ordinarySearchTiers + maxFuzzyRunes*maxFuzzyRuneScore - out[(n-1)&7], true
}
