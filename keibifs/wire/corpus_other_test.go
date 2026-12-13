//go:build !darwin

package wire

import "testing"

// attrCorpus off macOS: one synthetic page, so the tests build everywhere.
func attrCorpus(tb testing.TB) [][]Attr {
	page := make([]Attr, 200)
	for i := range page {
		page[i] = Attr{Type: 1, Mode: 0644, LinkCount: 1, UID: 501, GID: 20, Size: uint64(i * 4096),
			FileID: ItemID(1000 + i), ParentID: 2, ModifyTime: Time(1767225600e9 + i)}
	}
	return [][]Attr{page}
}
