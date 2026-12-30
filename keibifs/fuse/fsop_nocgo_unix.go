//go:build !cgo && (linux || darwin)

// SPDX-License-Identifier: MIT
//
// The constants of fsop_cgo.go for a build without cgo on Linux and macOS:
// error codes and open flags come from syscall, the rest are fsop_cgo.go's
// fixed values. ENOATTR and the xattr flags differ per platform.

package fuse

import "syscall"

// Error codes reported by FUSE file systems.
const (
	E2BIG           = int(syscall.E2BIG)
	EACCES          = int(syscall.EACCES)
	EADDRINUSE      = int(syscall.EADDRINUSE)
	EADDRNOTAVAIL   = int(syscall.EADDRNOTAVAIL)
	EAFNOSUPPORT    = int(syscall.EAFNOSUPPORT)
	EAGAIN          = int(syscall.EAGAIN)
	EALREADY        = int(syscall.EALREADY)
	EBADF           = int(syscall.EBADF)
	EBADMSG         = int(syscall.EBADMSG)
	EBUSY           = int(syscall.EBUSY)
	ECANCELED       = int(syscall.ECANCELED)
	ECHILD          = int(syscall.ECHILD)
	ECONNABORTED    = int(syscall.ECONNABORTED)
	ECONNREFUSED    = int(syscall.ECONNREFUSED)
	ECONNRESET      = int(syscall.ECONNRESET)
	EDEADLK         = int(syscall.EDEADLK)
	EDESTADDRREQ    = int(syscall.EDESTADDRREQ)
	EDOM            = int(syscall.EDOM)
	EEXIST          = int(syscall.EEXIST)
	EFAULT          = int(syscall.EFAULT)
	EFBIG           = int(syscall.EFBIG)
	EHOSTUNREACH    = int(syscall.EHOSTUNREACH)
	EIDRM           = int(syscall.EIDRM)
	EILSEQ          = int(syscall.EILSEQ)
	EINPROGRESS     = int(syscall.EINPROGRESS)
	EINTR           = int(syscall.EINTR)
	EINVAL          = int(syscall.EINVAL)
	EIO             = int(syscall.EIO)
	EISCONN         = int(syscall.EISCONN)
	EISDIR          = int(syscall.EISDIR)
	ELOOP           = int(syscall.ELOOP)
	EMFILE          = int(syscall.EMFILE)
	EMLINK          = int(syscall.EMLINK)
	EMSGSIZE        = int(syscall.EMSGSIZE)
	ENAMETOOLONG    = int(syscall.ENAMETOOLONG)
	ENETDOWN        = int(syscall.ENETDOWN)
	ENETRESET       = int(syscall.ENETRESET)
	ENETUNREACH     = int(syscall.ENETUNREACH)
	ENFILE          = int(syscall.ENFILE)
	ENOBUFS         = int(syscall.ENOBUFS)
	ENODATA         = int(syscall.ENODATA)
	ENODEV          = int(syscall.ENODEV)
	ENOENT          = int(syscall.ENOENT)
	ENOEXEC         = int(syscall.ENOEXEC)
	ENOLCK          = int(syscall.ENOLCK)
	ENOLINK         = int(syscall.ENOLINK)
	ENOMEM          = int(syscall.ENOMEM)
	ENOMSG          = int(syscall.ENOMSG)
	ENOPROTOOPT     = int(syscall.ENOPROTOOPT)
	ENOSPC          = int(syscall.ENOSPC)
	ENOSR           = int(syscall.ENOSR)
	ENOSTR          = int(syscall.ENOSTR)
	ENOSYS          = int(syscall.ENOSYS)
	ENOTCONN        = int(syscall.ENOTCONN)
	ENOTDIR         = int(syscall.ENOTDIR)
	ENOTEMPTY       = int(syscall.ENOTEMPTY)
	ENOTRECOVERABLE = int(syscall.ENOTRECOVERABLE)
	ENOTSOCK        = int(syscall.ENOTSOCK)
	ENOTSUP         = int(syscall.ENOTSUP)
	ENOTTY          = int(syscall.ENOTTY)
	ENXIO           = int(syscall.ENXIO)
	EOPNOTSUPP      = int(syscall.EOPNOTSUPP)
	EOVERFLOW       = int(syscall.EOVERFLOW)
	EOWNERDEAD      = int(syscall.EOWNERDEAD)
	EPERM           = int(syscall.EPERM)
	EPIPE           = int(syscall.EPIPE)
	EPROTO          = int(syscall.EPROTO)
	EPROTONOSUPPORT = int(syscall.EPROTONOSUPPORT)
	EPROTOTYPE      = int(syscall.EPROTOTYPE)
	ERANGE          = int(syscall.ERANGE)
	EROFS           = int(syscall.EROFS)
	ESPIPE          = int(syscall.ESPIPE)
	ESRCH           = int(syscall.ESRCH)
	ETIME           = int(syscall.ETIME)
	ETIMEDOUT       = int(syscall.ETIMEDOUT)
	ETXTBSY         = int(syscall.ETXTBSY)
	EWOULDBLOCK     = int(syscall.EWOULDBLOCK)
	EXDEV           = int(syscall.EXDEV)
)

// Flags used in FileSystemInterface.Create and FileSystemInterface.Open.
const (
	O_RDONLY  = int(syscall.O_RDONLY)
	O_WRONLY  = int(syscall.O_WRONLY)
	O_RDWR    = int(syscall.O_RDWR)
	O_APPEND  = int(syscall.O_APPEND)
	O_CREAT   = int(syscall.O_CREAT)
	O_EXCL    = int(syscall.O_EXCL)
	O_TRUNC   = int(syscall.O_TRUNC)
	O_ACCMODE = int(syscall.O_ACCMODE)
)

// File type and permission bits.
const (
	S_IFMT   = 0170000
	S_IFBLK  = 0060000
	S_IFCHR  = 0020000
	S_IFIFO  = 0010000
	S_IFREG  = 0100000
	S_IFDIR  = 0040000
	S_IFLNK  = 0120000
	S_IFSOCK = 0140000

	S_IRWXU = 00700
	S_IRUSR = 00400
	S_IWUSR = 00200
	S_IXUSR = 00100
	S_IRWXG = 00070
	S_IRGRP = 00040
	S_IWGRP = 00020
	S_IXGRP = 00010
	S_IRWXO = 00007
	S_IROTH = 00004
	S_IWOTH = 00002
	S_IXOTH = 00001
	S_ISUID = 04000
	S_ISGID = 02000
	S_ISVTX = 01000
)

// BSD file flags (Windows file attributes).
const (
	UF_HIDDEN   = 0x00008000
	UF_READONLY = 0x00001000
	UF_SYSTEM   = 0x00000080
	UF_ARCHIVE  = 0x00000800
)

// Access flags
const (
	F_OK      = 0
	R_OK      = 4
	W_OK      = 2
	X_OK      = 1
	DELETE_OK = 0x40000000 // Delete access check [Windows only]
)

// Flags used in Utimens and Utimens3.
const (
	UTIME_NOW  = (1 << 30) - 1
	UTIME_OMIT = (1 << 30) - 2
)

// Flags used in FileSystemRename3.Rename3.
const (
	RENAME_NOREPLACE = 1 << 0
	RENAME_EXCHANGE  = 1 << 1
	RENAME_WHITEOUT  = 1 << 2
)

// Notify actions.
const (
	NOTIFY_MKDIR    = 0x0001
	NOTIFY_RMDIR    = 0x0002
	NOTIFY_CREATE   = 0x0004
	NOTIFY_UNLINK   = 0x0008
	NOTIFY_CHMOD    = 0x0010
	NOTIFY_CHOWN    = 0x0020
	NOTIFY_UTIME    = 0x0040
	NOTIFY_CHFLAGS  = 0x0080
	NOTIFY_TRUNCATE = 0x0100
)
