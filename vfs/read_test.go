package vfs

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/rclone/rclone/fstest/mockobject"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Open a file for write
func readHandleCreate(t *testing.T) (r *fstest.Run, vfs *VFS, fh *ReadFileHandle) {
	r, vfs = newTestVFS(t)

	file1 := r.WriteObject(context.Background(), "dir/file1", "0123456789abcdef", t1)
	r.CheckRemoteItems(t, file1)

	h, err := vfs.OpenFile("dir/file1", os.O_RDONLY, 0777)
	require.NoError(t, err)
	fh, ok := h.(*ReadFileHandle)
	require.True(t, ok)

	return r, vfs, fh
}

// read data from the string
func readString(t *testing.T, fh *ReadFileHandle, n int) string {
	buf := make([]byte, n)
	n, err := fh.Read(buf)
	if err != io.EOF {
		assert.NoError(t, err)
	}
	return string(buf[:n])
}

func TestReadFileHandleMethods(t *testing.T) {
	_, _, fh := readHandleCreate(t)

	// String
	assert.Equal(t, "dir/file1 (r)", fh.String())
	assert.Equal(t, "<nil *ReadFileHandle>", (*ReadFileHandle)(nil).String())
	assert.Equal(t, "<nil *ReadFileHandle.file>", new(ReadFileHandle).String())

	// Name
	assert.Equal(t, "dir/file1", fh.Name())

	// Node
	node := fh.Node()
	assert.Equal(t, "file1", node.Name())

	// Size
	assert.Equal(t, int64(16), fh.Size())

	// Read 1
	assert.Equal(t, "0", readString(t, fh, 1))

	// Read remainder
	assert.Equal(t, "123456789abcdef", readString(t, fh, 256))

	// Read EOF
	buf := make([]byte, 16)
	_, err := fh.Read(buf)
	assert.Equal(t, io.EOF, err)

	// Stat
	var fi os.FileInfo
	fi, err = fh.Stat()
	assert.NoError(t, err)
	assert.Equal(t, int64(16), fi.Size())
	assert.Equal(t, "file1", fi.Name())

	// Close
	assert.False(t, fh.closed)
	assert.Equal(t, nil, fh.Close())
	assert.True(t, fh.closed)

	// Close again
	assert.Equal(t, ECLOSED, fh.Close())
}

func TestReadFileHandleSeek(t *testing.T) {
	_, _, fh := readHandleCreate(t)

	assert.Equal(t, "0", readString(t, fh, 1))

	// 0 means relative to the origin of the file,
	n, err := fh.Seek(5, io.SeekStart)
	assert.NoError(t, err)
	assert.Equal(t, int64(5), n)
	assert.Equal(t, "5", readString(t, fh, 1))

	// 1 means relative to the current offset
	n, err = fh.Seek(-3, io.SeekCurrent)
	assert.NoError(t, err)
	assert.Equal(t, int64(3), n)
	assert.Equal(t, "3", readString(t, fh, 1))

	// 2 means relative to the end.
	n, err = fh.Seek(-3, io.SeekEnd)
	assert.NoError(t, err)
	assert.Equal(t, int64(13), n)
	assert.Equal(t, "d", readString(t, fh, 1))

	// Seek off the end
	_, err = fh.Seek(100, io.SeekStart)
	assert.NoError(t, err)

	// Get the error on read
	buf := make([]byte, 16)
	l, err := fh.Read(buf)
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, 0, l)

	// Check if noSeek is set we get an error
	fh.noSeek = true
	_, err = fh.Seek(0, io.SeekStart)
	assert.Equal(t, ESPIPE, err)

	// Close
	assert.Equal(t, nil, fh.Close())
}

func TestReadFileHandleReadAt(t *testing.T) {
	_, _, fh := readHandleCreate(t)

	// read from start
	buf := make([]byte, 1)
	n, err := fh.ReadAt(buf, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, "0", string(buf[:n]))

	// seek forwards
	n, err = fh.ReadAt(buf, 5)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, "5", string(buf[:n]))

	// seek backwards
	n, err = fh.ReadAt(buf, 1)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, "1", string(buf[:n]))

	// read exactly to the end
	buf = make([]byte, 6)
	n, err = fh.ReadAt(buf, 10)
	require.NoError(t, err)
	assert.Equal(t, 6, n)
	assert.Equal(t, "abcdef", string(buf[:n]))

	// read off the end
	buf = make([]byte, 256)
	n, err = fh.ReadAt(buf, 10)
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, 6, n)
	assert.Equal(t, "abcdef", string(buf[:n]))

	// read starting off the end
	n, err = fh.ReadAt(buf, 100)
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, 0, n)

	// check noSeek gives an error
	fh.noSeek = true
	_, err = fh.ReadAt(buf, 100)
	assert.Equal(t, ESPIPE, err)

	// Properly close the file
	assert.NoError(t, fh.Close())

	// check reading on closed file
	fh.noSeek = true
	_, err = fh.ReadAt(buf, 100)
	assert.Equal(t, ECLOSED, err)
}

func TestReadFileHandleFlush(t *testing.T) {
	_, _, fh := readHandleCreate(t)

	// Check Flush does nothing if read not called
	err := fh.Flush()
	assert.NoError(t, err)
	assert.False(t, fh.closed)

	// Read data
	buf := make([]byte, 256)
	n, err := fh.Read(buf)
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, 16, n)

	// Check Flush does nothing if read called
	err = fh.Flush()
	assert.NoError(t, err)
	assert.False(t, fh.closed)

	// Check flush does nothing if called again
	err = fh.Flush()
	assert.NoError(t, err)
	assert.False(t, fh.closed)

	// Properly close the file
	assert.NoError(t, fh.Close())
}

func TestReadFileHandleRelease(t *testing.T) {
	_, _, fh := readHandleCreate(t)

	// Check Release does nothing if file not read from
	err := fh.Release()
	assert.NoError(t, err)
	assert.False(t, fh.closed)

	// Read data
	buf := make([]byte, 256)
	n, err := fh.Read(buf)
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, 16, n)

	// Check Release closes file
	err = fh.Release()
	assert.NoError(t, err)
	assert.True(t, fh.closed)

	// Check Release does nothing if called again
	err = fh.Release()
	assert.NoError(t, err)
	assert.True(t, fh.closed)
}

// TestReadFileHandleResyncAfterReplace checks that a handle opened after
// the file was replaced outside the VFS, with the old size still in the
// directory listing, reads the replacement in full.
func TestReadFileHandleResyncAfterReplace(t *testing.T) {
	for _, tc := range []struct {
		name     string
		oldSize  int
		newSize  int
		bufSize  int
		off      int64
		wantN    int
		exactEOF bool // err must be io.EOF, otherwise nil or io.EOF
	}{
		{name: "shrink", oldSize: 4000, newSize: 3000, bufSize: 4096, off: 0, wantN: 3000, exactEOF: true},
		{name: "growth from old size", oldSize: 3000, newSize: 5000, bufSize: 2000, off: 3000, wantN: 2000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cfg := fs.AddConfig(context.Background())
			cfg.LowLevelRetries = 0
			root := t.TempDir()
			name := filepath.Join(root, "file")
			require.NoError(t, os.WriteFile(name, bytes.Repeat([]byte("a"), tc.oldSize), 0600))
			f, err := fs.NewFs(ctx, root)
			require.NoError(t, err)
			opt := vfscommon.Opt
			opt.NoChecksum = true
			opt.ReadWait = 0
			v := New(ctx, f, &opt)
			t.Cleanup(v.Shutdown)

			// List the directory so the old size is cached
			dir, err := v.Root()
			require.NoError(t, err)
			_, err = dir.ReadDirAll()
			require.NoError(t, err)

			// Replace the file by renaming a new one over it
			replacement := filepath.Join(root, "replacement")
			require.NoError(t, os.WriteFile(replacement, bytes.Repeat([]byte("b"), tc.newSize), 0600))
			require.NoError(t, os.Rename(replacement, name))

			h, err := v.OpenFile("file", os.O_RDONLY, 0)
			require.NoError(t, err)
			defer func() { assert.NoError(t, h.Close()) }()
			buf := make([]byte, tc.bufSize)
			n, err := h.ReadAt(buf, tc.off)
			assert.Equal(t, tc.wantN, n)
			assert.Equal(t, bytes.Repeat([]byte("b"), tc.wantN), buf[:n])
			if tc.exactEOF {
				assert.Equal(t, io.EOF, err)
			} else if err != nil {
				assert.Equal(t, io.EOF, err)
			}
		})
	}
}

// shortOpenObject reports a size larger than the content its Open delivers
type shortOpenObject struct {
	*mockobject.ContentMockObject
	size int64
}

// Size returns the size the object claims
func (o *shortOpenObject) Size() int64 { return o.size }

// TestReadFileHandleShortTransferErrors checks that a backend delivering
// fewer bytes than the size it reports ends the read in an error.
func TestReadFileHandleShortTransferErrors(t *testing.T) {
	ctx, cfg := fs.AddConfig(context.Background())
	cfg.LowLevelRetries = 0
	fMock, err := mockfs.NewFs(ctx, "test", "root", nil)
	require.NoError(t, err)
	mfs := fMock.(*mockfs.Fs)
	content := mockobject.New("file").WithContent([]byte("0123456789"), mockobject.SeekModeRegular)
	mfs.AddObject(&shortOpenObject{ContentMockObject: content, size: 16})

	opt := vfscommon.Opt
	opt.NoChecksum = true
	opt.ReadWait = 0
	v := New(ctx, mfs, &opt)
	t.Cleanup(v.Shutdown)

	h, err := v.OpenFile("file", os.O_RDONLY, 0)
	require.NoError(t, err)
	defer func() { assert.NoError(t, h.Close()) }()
	buf := make([]byte, 16)
	_, err = h.ReadAt(buf, 0)
	require.Error(t, err)
	assert.NotEqual(t, io.EOF, err)
}
