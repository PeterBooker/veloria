// Copyright 2011 The Go Authors.  All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package index

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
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
	if size == 0 {
		return mmapData{f, nil}, nil
	}
	h, err := syscall.CreateFileMapping(syscall.Handle(f.Fd()), nil, syscall.PAGE_READONLY, uint32(size>>32), uint32(size), nil)
	if err != nil {
		return mmapData{}, fmt.Errorf("CreateFileMapping %s: %w", f.Name(), err)
	}
	// The view keeps the mapping object alive, so the handle is not needed
	// once the view exists.
	defer func() { _ = syscall.CloseHandle(h) }()

	addr, err := syscall.MapViewOfFile(h, syscall.FILE_MAP_READ, 0, 0, 0)
	if err != nil {
		return mmapData{}, fmt.Errorf("MapViewOfFile %s: %w", f.Name(), err)
	}
	data := (*[1 << 30]byte)(unsafe.Pointer(addr))
	return mmapData{f, data[:size]}, nil
}

func (m *mmapData) close() error {
	var err error
	if m.d != nil {
		err = syscall.UnmapViewOfFile(uintptr(unsafe.Pointer(&m.d[0])))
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
