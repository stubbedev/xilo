package cli

import (
	"syscall"
	"unsafe"
)

const direntIno = unsafe.Offsetof(syscall.Dirent{}.Fileno)
