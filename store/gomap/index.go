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

func (x *kindIndex) delete(key string) {
	i, found := slices.BinarySearch(x.keys, key)
	if !found {
		return
	}
	x.keys = slices.Delete(x.keys, i, i+1)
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
	end := min(start+limit, len(x.keys))
	return slices.Clone(x.keys[start:end])
}
