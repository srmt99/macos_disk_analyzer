package main

/*
#include <errno.h>
#include <stdlib.h>
#include <string.h>
#include <sys/attr.h>
#include <sys/vnode.h>
#include <unistd.h>

// sa_bulk reads the next batch of entries of an open folder, together with
// the attributes the scanner needs, in a single system call. With clones set
// it also asks which files are copy-on-write copies of each other (APFS only).
static int sa_bulk(int fd, void *buf, size_t size, int clones) {
	struct attrlist al;
	memset(&al, 0, sizeof(al));
	al.bitmapcount = ATTR_BIT_MAP_COUNT;
	al.commonattr = ATTR_CMN_RETURNED_ATTRS | ATTR_CMN_NAME | ATTR_CMN_ERROR |
	                ATTR_CMN_OBJTYPE | ATTR_CMN_FLAGS | ATTR_CMN_FILEID;
	al.fileattr = ATTR_FILE_LINKCOUNT | ATTR_FILE_ALLOCSIZE;
	if (clones) {
		al.forkattr = ATTR_CMNEXT_CLONEID | ATTR_CMNEXT_CLONE_REFCNT;
	}
	int n = getattrlistbulk(fd, &al, buf, size, clones ? FSOPT_ATTR_CMN_EXTENDED : 0);
	return n < 0 ? -errno : n;
}

// sa_volume_used returns the bytes one volume takes, or -1. The volumes of an
// APFS disk share its free space, so statfs cannot tell them apart.
static long long sa_volume_used(const char *path) {
	struct attrlist al;
	struct {
		u_int32_t length;
		off_t     used;
	} __attribute__((aligned(4), packed)) buf;
	memset(&al, 0, sizeof(al));
	al.bitmapcount = ATTR_BIT_MAP_COUNT;
	al.volattr = ATTR_VOL_INFO | ATTR_VOL_SPACEUSED;
	if (getattrlist(path, &al, &buf, sizeof(buf), 0) != 0) return -1;
	return buf.used;
}
*/
import "C"

import (
	"encoding/binary"
	"syscall"
	"unsafe"
)

// entry is one item of a folder as returned by bulkRead.
type entry struct {
	name  []byte // only valid during the callback
	isDir bool
	flags uint32 // BSD flags (st_flags)
	ino   uint64
	nlink uint32
	alloc int64 // bytes allocated on disk
	err   uint32

	// Clone information, zero where the file system has none. A file and
	// its copy-on-write copies carry the same cloneID for as long as they
	// are identical; a copy that is changed gets an id of its own.
	cloneID   uint64
	cloneRefs uint32 // how many files carry cloneID
}

// bulkRead calls fn for every entry of the open folder fd. It asks the kernel
// for names and sizes of a whole batch of entries at once (getattrlistbulk),
// which is several times faster than one lstat call per file.
func bulkRead(fd int, buf []byte, clones bool, fn func(e *entry)) error {
	le := binary.LittleEndian
	var e entry
	var ext C.int
	if clones {
		ext = 1
	}
	for {
		n := int(C.sa_bulk(C.int(fd), unsafe.Pointer(&buf[0]), C.size_t(len(buf)), ext))
		if n < 0 {
			return syscall.Errno(-n)
		}
		if n == 0 {
			return nil
		}
		rec := buf
		for i := 0; i < n; i++ {
			// Layout: length, the five "returned attributes" bitmaps, then
			// only the attributes that were actually returned, in bit order
			// (the error code comes first).
			length := le.Uint32(rec)
			common := le.Uint32(rec[4:])
			file := le.Uint32(rec[16:])
			fork := le.Uint32(rec[20:])
			p := 24

			e = entry{}
			if common&C.ATTR_CMN_ERROR != 0 {
				e.err = le.Uint32(rec[p:])
				p += 4
			}
			if common&C.ATTR_CMN_NAME != 0 {
				off := int(int32(le.Uint32(rec[p:])))
				size := int(le.Uint32(rec[p+4:]))
				if size > 0 {
					e.name = rec[p+off : p+off+size-1] // drop the trailing NUL
				}
				p += 8
			}
			if common&C.ATTR_CMN_OBJTYPE != 0 {
				e.isDir = le.Uint32(rec[p:]) == C.VDIR
				p += 4
			}
			if common&C.ATTR_CMN_FLAGS != 0 {
				e.flags = le.Uint32(rec[p:])
				p += 4
			}
			if common&C.ATTR_CMN_FILEID != 0 {
				e.ino = le.Uint64(rec[p:])
				p += 8
			}
			if file&C.ATTR_FILE_LINKCOUNT != 0 {
				e.nlink = le.Uint32(rec[p:])
				p += 4
			}
			if file&C.ATTR_FILE_ALLOCSIZE != 0 {
				e.alloc = int64(le.Uint64(rec[p:]))
				p += 8
			}
			if fork&C.ATTR_CMNEXT_CLONEID != 0 {
				e.cloneID = le.Uint64(rec[p:])
				p += 8
			}
			if fork&C.ATTR_CMNEXT_CLONE_REFCNT != 0 {
				e.cloneRefs = le.Uint32(rec[p:])
			}
			fn(&e)
			rec = rec[length:]
		}
	}
}

// volumeUsed is the space one volume takes, or 0 when it cannot be told.
func volumeUsed(path string) int64 {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	if n := int64(C.sa_volume_used(cpath)); n > 0 {
		return n
	}
	return 0
}
