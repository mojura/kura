package kura

import "github.com/mojura/kura/internal/tree"

type writeRequest struct {
	mutations []tree.Mutation
	barrier   func() error
	result    chan error
}
