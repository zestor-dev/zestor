package gomap

import "slices"

// kindIndex keeps the keys of one kind in ascending byte order. The map still
// owns the values; this is only the order ListPage, KeysPage, and GetAllPage
// walk. Insert and delete are O(n) because the slice has to move. A page is
// O(log n + limit).
type kindIndex struct {
	keys []string
}

func (x *kindIndex) insert(key string) {
	i, found := slices.BinarySearch(x.keys, key)
	if found {
		return
	}
	x.keys = slices.Insert(x.keys, i, key)
}

// insertMany merges keys into the index in place. keys must be sorted and
// unique. One merge is O(n+m); inserting the same keys one by one is O(n*m).
func (x *kindIndex) insertMany(keys []string) {
	if len(keys) == 0 {
		return
	}
	if len(x.keys) == 0 {
		x.keys = slices.Clone(keys)
		return
	}

	n, m := len(x.keys), len(keys)
	// Read new keys from the input slice. Writing into the index can overwrite
	// the appended copy of those keys before they are consumed.
	x.keys = append(x.keys, keys...)
	i, j, k := n-1, m-1, n+m-1
	for i >= 0 && j >= 0 {
		switch {
		case x.keys[i] > keys[j]:
			x.keys[k] = x.keys[i]
			i--
		case x.keys[i] < keys[j]:
			x.keys[k] = keys[j]
			j--
		default:
			x.keys[k] = x.keys[i]
			i--
			j--
		}
		k--
	}
	for j >= 0 {
		x.keys[k] = keys[j]
		j--
		k--
	}
	// Unprocessed original keys stay at the front. The merged tail sits at
	// k+1. Duplicates leave a gap between them.
	prefix, tail := i+1, k+1
	if tail != prefix {
		copy(x.keys[prefix:], x.keys[tail:])
	}
	x.keys = x.keys[:prefix+(n+m-tail)]
}

func (x *kindIndex) delete(key string) {
	i, found := slices.BinarySearch(x.keys, key)
	if !found {
		return
	}
	x.keys = slices.Delete(x.keys, i, i+1)
}

// deleteMany removes keys in one pass. keys must be sorted.
func (x *kindIndex) deleteMany(keys []string) {
	kept, from := 0, 0
	for _, key := range keys {
		i, found := slices.BinarySearch(x.keys[from:], key)
		if !found {
			continue
		}
		kept += copy(x.keys[kept:], x.keys[from:from+i])
		from += i + 1
	}
	kept += copy(x.keys[kept:], x.keys[from:])
	clear(x.keys[kept:])
	x.keys = x.keys[:kept]
}

// page returns up to limit keys strictly after `after`. A missing after key
// still means "strictly greater", matching Pager.
func (x *kindIndex) page(after *string, limit int) []string {
	start := 0
	if after != nil {
		i, found := slices.BinarySearch(x.keys, *after)
		if found {
			start = i + 1
		} else {
			start = i
		}
	}
	if start >= len(x.keys) {
		return nil
	}
	// start+limit overflows when start > 0 and limit is near MaxInt.
	n := len(x.keys) - start
	if limit < n {
		n = limit
	}
	return slices.Clone(x.keys[start : start+n])
}
