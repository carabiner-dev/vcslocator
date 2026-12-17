// SPDX-FileCopyrightText: Copyright 2026 Carabiner Systems, Inc
// SPDX-License-Identifier: Apache-2.0

package vcslocator

import (
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/storage"
	"github.com/go-git/go-git/v5/storage/memory"
)

// ErrTooLarge is the failure of a clone or fetch that brings more than it
// may (WithMaxSize).
var ErrTooLarge = errors.New("the repository is larger than the most that is read")

// newStorage returns where a clone keeps its objects: in memory, and no
// more of them than maxSize bytes. Zero is no limit.
func newStorage(maxSize int64) storage.Storer {
	if maxSize <= 0 {
		return memory.NewStorage()
	}
	return &cappedStorage{Storage: memory.NewStorage(), max: maxSize}
}

// cappedStorage is an in-memory git storage that refuses to hold more than
// a number of bytes of objects. A fetch stores each object it receives
// through SetEncodedObject, so refusing one there stops the transfer.
//
// The limit is checked as each object arrives whole: the object that
// crosses it has already been read, so what is held at most is the limit
// and one object more.
type cappedStorage struct {
	*memory.Storage
	max  int64
	held atomic.Int64
}

func (s *cappedStorage) SetEncodedObject(obj plumbing.EncodedObject) (plumbing.Hash, error) {
	// An object the storage already holds is not held twice.
	if s.HasEncodedObject(obj.Hash()) == nil {
		return obj.Hash(), nil
	}
	if held := s.held.Add(obj.Size()); held > s.max {
		return plumbing.ZeroHash, fmt.Errorf("%w: over %d bytes of objects", ErrTooLarge, s.max)
	}
	return s.Storage.SetEncodedObject(obj)
}
