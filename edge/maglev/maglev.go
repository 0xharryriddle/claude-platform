// Package maglev builds Maglev consistent-hashing lookup tables
// (Eisenbud et al., NSDI 2016; handbook §8.2).
package maglev

import (
	"errors"
	"hash/fnv"
	"math/big"
)

// DefaultM is the table size: a prime much larger than the backend count.
const DefaultM = 65537

// Build returns a table of length m whose entries index backends. Each
// backend owns close to m/len(backends) slots, and removing a backend
// reassigns only the slots it owned.
func Build(backends []string, m int) ([]int, error) {
	n := len(backends)
	switch {
	case n == 0:
		return nil, errors.New("maglev: no backends")
	case !big.NewInt(int64(m)).ProbablyPrime(0):
		return nil, errors.New("maglev: table size must be prime")
	case n > m:
		return nil, errors.New("maglev: more backends than slots")
	}
	offset := make([]int, n)
	skip := make([]int, n)
	for i, b := range backends {
		offset[i] = int(hash(0, b) % uint64(m))
		skip[i] = int(hash(1, b)%uint64(m-1)) + 1 // 1..m-1, coprime with prime m
	}
	next := make([]int, n) // next index in each backend's permutation
	table := make([]int, m)
	for i := range table {
		table[i] = -1
	}
	for filled := 0; ; {
		for i := 0; i < n; i++ { // backends take turns claiming their next free slot
			c := (offset[i] + next[i]*skip[i]) % m
			for table[c] >= 0 {
				next[i]++
				c = (offset[i] + next[i]*skip[i]) % m
			}
			table[c] = i
			next[i]++
			if filled++; filled == m {
				return table, nil
			}
		}
	}
}

// Modulo returns the table that plain hash % n would give: t[i] = i % n.
// It is the contrast for Build: changing n remaps most keys.
func Modulo(n, m int) []int {
	t := make([]int, m)
	for i := range t {
		t[i] = i % n
	}
	return t
}

func hash(seed byte, s string) uint64 {
	h := fnv.New64a()
	h.Write([]byte{seed})
	h.Write([]byte(s))
	return h.Sum64()
}
