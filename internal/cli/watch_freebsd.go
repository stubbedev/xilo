package cli

import (
	"syscall"
	"unsafe"
)

const (
	eventsOpenFlags = syscall.O_RDONLY | syscall.O_DIRECTORY

	direntIno = unsafe.Offsetof(syscall.Dirent{}.Fileno)
)
