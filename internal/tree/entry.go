package tree

import "github.com/mojura/kura/internal/valuelog"

// Entry is a leaf record. Its inline slices reference immutable page data.
type Entry struct {
	Key   []byte
	Value []byte
	Ref   valuelog.Ref
}
