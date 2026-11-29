// Copyright 2011 The Go Authors.  All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package index

import (
	"fmt"
	"os"
	"syscall"
)

func mmapFile(f *os.File) (mmapData, error) {
	st, err := f.Stat()
	if err != nil {
		return mmapData{}, err
	}
	size := st.Size()
	if int64(int(size+4095)) != size+4095 {
		return mmapData{}, fmt.Errorf("%s: too large for mmap", f.Name())
	}
	n := int(size)
	if n == 0 {
		return mmapData{f, nil}, nil
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, (n+4095)&^4095, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return mmapData{}, fmt.Errorf("mmap %s: %w", f.Name(), err)
	}
	return mmapData{f, data[:n]}, nil
}

func (m *mmapData) close() error {
	var err error
	if m.d != nil {
		err = syscall.Munmap(m.d[:cap(m.d)])
		m.d = nil
	}
	if m.f != nil {
		if cerr := m.f.Close(); err == nil {
			err = cerr
		}
		m.f = nil
	}
	return err
}
