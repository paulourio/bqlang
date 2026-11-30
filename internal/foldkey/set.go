package foldkey

import "strings"

// UpperSet is a set of words that finds strings.ToUpper(key) among them,
// like Upper on a map of the words, without hashing or copying the key.
// The scanner-token pass and the statement splitter look up every SQL
// identifier of a document after each edit, and a map lookup hashes the
// whole key. An UpperSet narrows the words by the key's length and first
// letter and compares a key of up to eight bytes, packed into one
// integer, with one comparison per word.
type UpperSet struct {
	words   map[string]struct{}
	buckets [][32][]upperSetEntry // by length, then by bucketOf(the first byte)
}

type upperSetEntry struct {
	word string
	// packed is packWord(word) when word is packedLen or fewer letters,
	// and 0 otherwise.
	packed uint64
}

// packedLen is the longest key Lookup compares packed.
const packedLen = 8

const (
	caseBit  = 'a' - 'A'          // tells the cases of an ASCII letter apart
	caseBits = 0x2020202020202020 // caseBit in each byte
	highBits = 0x8080808080808080 // the high bit of each byte
)

// NewUpperSet returns the set of words.
func NewUpperSet(words []string) *UpperSet {
	s := &UpperSet{words: make(map[string]struct{}, len(words))}
	for _, w := range words {
		s.words[w] = struct{}{}
	}

	for w := range s.words {
		// strings.ToUpper never returns a lower-case ASCII letter, and it
		// returns an ASCII word only for an ASCII key, which Lookup folds
		// itself. Every other word is found through the map.
		if w == "" || w != strings.ToUpper(w) || !isASCII(w) {
			continue
		}

		for len(s.buckets) <= len(w) {
			s.buckets = append(s.buckets, [32][]upperSetEntry{})
		}

		e := upperSetEntry{word: w}
		if len(w) <= packedLen && isLetters(w) {
			e.packed = packWord(w)
		}

		b := &s.buckets[len(w)][bucketOf(w[0])]
		*b = append(*b, e)
	}

	return s
}

// Has reports whether strings.ToUpper(key) is in s.
func (s *UpperSet) Has(key string) bool {
	_, ok := s.Lookup(key)

	return ok
}

// Lookup returns strings.ToUpper(key) and true when it is in s, and ""
// and false otherwise. It does not allocate when key is ASCII.
func (s *UpperSet) Lookup(key string) (string, bool) {
	n := len(key)
	if n == 0 || n > packedLen {
		return s.lookupLong(key)
	}

	var packed uint64
	for i := n - 1; i >= 0; i-- {
		packed = packed<<8 | uint64(key[i])
	}

	if packed&highBits != 0 {
		return s.lookupFolded(key)
	}

	if n >= len(s.buckets) {
		return "", false
	}

	packed |= caseBits >> (8 * (packedLen - n))
	for _, e := range s.buckets[n][bucketOf(key[0])] {
		if e.packed == packed || e.packed == 0 && equalUpperASCII(key, e.word) {
			return e.word, true
		}
	}

	return "", false
}

// lookupLong is Lookup for a key that is empty or longer than packedLen
// bytes.
func (s *UpperSet) lookupLong(key string) (string, bool) {
	if key == "" || !isASCII(key) {
		return s.lookupFolded(key)
	}

	if len(key) >= len(s.buckets) {
		return "", false
	}

	for _, e := range s.buckets[len(key)][bucketOf(key[0])] {
		if equalUpperASCII(key, e.word) {
			return e.word, true
		}
	}

	return "", false
}

// lookupFolded is Lookup for any key, through strings.ToUpper, which
// allocates unless key is already upper case.
func (s *UpperSet) lookupFolded(key string) (string, bool) {
	upper := strings.ToUpper(key)
	if _, ok := s.words[upper]; ok {
		return upper, true
	}

	return "", false
}

// packWord packs word, at most packedLen bytes long, into a little-endian
// integer with the case bit of each byte set. Setting the case bit maps
// only the two cases of a letter to its lower-case form, so the packed
// forms of a key and of a word of letters are equal exactly when the key
// equals the word ignoring ASCII case.
func packWord(word string) uint64 {
	var packed uint64
	for i := range len(word) {
		packed |= uint64(word[i]|caseBit) << (8 * i)
	}

	return packed
}

// bucketOf returns the bucket of a word that starts with first. Keeping
// the low five bits drops the case bit, so both cases of a letter share
// the bucket of that letter.
func bucketOf(first byte) int {
	return int(first & 31)
}

// equalUpperASCII reports whether the ASCII key, upper-cased, equals
// upper.
func equalUpperASCII(key, upper string) bool {
	if len(key) != len(upper) {
		return false
	}

	for i := range len(key) {
		c := key[i]
		if 'a' <= c && c <= 'z' {
			c -= caseBit
		}

		if c != upper[i] {
			return false
		}
	}

	return true
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}

	return true
}

func isLetters(s string) bool {
	for i := range len(s) {
		if c := s[i] | caseBit; c < 'a' || c > 'z' {
			return false
		}
	}

	return true
}
