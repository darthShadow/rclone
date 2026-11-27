package union

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/union/upstream"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/fstests"
	"github.com/rclone/rclone/lib/random"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MakeTestDirs makes directories in /tmp for testing
func MakeTestDirs(t *testing.T, n int) (dirs []string) {
	for i := 1; i <= n; i++ {
		dir := t.TempDir()
		dirs = append(dirs, dir)
	}
	return dirs
}

func (f *Fs) TestInternalReadOnly(t *testing.T) {
	if f.name != "TestUnionRO" {
		t.Skip("Only on RO union")
	}
	dir := "TestInternalReadOnly"
	ctx := context.Background()
	rofs := f.upstreams[len(f.upstreams)-1]
	assert.False(t, rofs.IsWritable())

	// Put a file onto the read only fs
	contents := random.String(50)
	file1 := fstest.NewItem(dir+"/file.txt", contents, time.Now())
	obj1 := fstests.PutTestContents(ctx, t, rofs, &file1, contents, true)

	// Check read from readonly fs via union
	o, err := f.NewObject(ctx, file1.Path)
	require.NoError(t, err)
	assert.Equal(t, int64(50), o.Size())

	// Now call Update on the union Object with new data
	contents2 := random.String(100)
	file2 := fstest.NewItem(dir+"/file.txt", contents2, time.Now())
	in := bytes.NewBufferString(contents2)
	src := object.NewStaticObjectInfo(file2.Path, file2.ModTime, file2.Size, true, nil, nil)
	err = o.Update(ctx, in, src)
	require.NoError(t, err)
	assert.Equal(t, int64(100), o.Size())

	// Check we read the new object via the union
	o, err = f.NewObject(ctx, file1.Path)
	require.NoError(t, err)
	assert.Equal(t, int64(100), o.Size())

	// Remove the object
	assert.NoError(t, o.Remove(ctx))

	// Check we read the old object in the read only layer now
	o, err = f.NewObject(ctx, file1.Path)
	require.NoError(t, err)
	assert.Equal(t, int64(50), o.Size())

	// Remove file and dir from read only fs
	assert.NoError(t, obj1.Remove(ctx))
	assert.NoError(t, rofs.Rmdir(ctx, dir))
}

func (f *Fs) InternalTest(t *testing.T) {
	t.Run("ReadOnly", f.TestInternalReadOnly)
}

var _ fstests.InternalTester = (*Fs)(nil)

// This specifically tests a union of local which can Move but not
// Copy and :memory: which can Copy but not Move to makes sure that
// the resulting union can Move
func TestMoveCopy(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("Skipping as -remote set")
	}
	ctx := context.Background()
	dirs := MakeTestDirs(t, 1)
	fsString := fmt.Sprintf(":union,upstreams='%s :memory:bucket':", dirs[0])
	f, err := fs.NewFs(ctx, fsString)
	require.NoError(t, err)

	unionFs := f.(*Fs)
	fLocal := unionFs.upstreams[0].Fs
	fMemory := unionFs.upstreams[1].Fs

	if runtime.GOOS == "darwin" {
		// need to disable as this test specifically tests a local that can't Copy
		f.Features().Disable("Copy")
		fLocal.Features().Disable("Copy")
	}

	t.Run("Features", func(t *testing.T) {
		assert.NotNil(t, f.Features().Move)
		assert.Nil(t, f.Features().Copy)

		// Check underlying are as we are expect
		assert.NotNil(t, fLocal.Features().Move)
		assert.Nil(t, fLocal.Features().Copy)
		assert.Nil(t, fMemory.Features().Move)
		assert.NotNil(t, fMemory.Features().Copy)
	})

	// Put a file onto the local fs
	contentsLocal := random.String(50)
	fileLocal := fstest.NewItem("local.txt", contentsLocal, time.Now())
	_ = fstests.PutTestContents(ctx, t, fLocal, &fileLocal, contentsLocal, true)
	objLocal, err := f.NewObject(ctx, fileLocal.Path)
	require.NoError(t, err)

	// Put a file onto the memory fs
	contentsMemory := random.String(60)
	fileMemory := fstest.NewItem("memory.txt", contentsMemory, time.Now())
	_ = fstests.PutTestContents(ctx, t, fMemory, &fileMemory, contentsMemory, true)
	objMemory, err := f.NewObject(ctx, fileMemory.Path)
	require.NoError(t, err)

	fstest.CheckListing(t, f, []fstest.Item{fileLocal, fileMemory})

	t.Run("MoveLocal", func(t *testing.T) {
		fileLocal.Path = "local-renamed.txt"
		_, err := operations.Move(ctx, f, nil, fileLocal.Path, objLocal)
		require.NoError(t, err)
		fstest.CheckListing(t, f, []fstest.Item{fileLocal, fileMemory})

		// Check can retrieve object from union
		obj, err := f.NewObject(ctx, fileLocal.Path)
		require.NoError(t, err)
		assert.Equal(t, fileLocal.Size, obj.Size())

		// Check can retrieve object from underlying
		obj, err = fLocal.NewObject(ctx, fileLocal.Path)
		require.NoError(t, err)
		assert.Equal(t, fileLocal.Size, obj.Size())

		t.Run("MoveMemory", func(t *testing.T) {
			fileMemory.Path = "memory-renamed.txt"
			_, err := operations.Move(ctx, f, nil, fileMemory.Path, objMemory)
			require.NoError(t, err)
			fstest.CheckListing(t, f, []fstest.Item{fileLocal, fileMemory})

			// Check can retrieve object from union
			obj, err := f.NewObject(ctx, fileMemory.Path)
			require.NoError(t, err)
			assert.Equal(t, fileMemory.Size, obj.Size())

			// Check can retrieve object from underlying
			obj, err = fMemory.NewObject(ctx, fileMemory.Path)
			require.NoError(t, err)
			assert.Equal(t, fileMemory.Size, obj.Size())
		})
	})
}

// Test Refresh rereads the metadata of the upstream object the union
// object was found on after an outside replacement
func TestObjectRefreshForwards(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("Skipping as -remote set")
	}
	ctx := context.Background()
	dirs := MakeTestDirs(t, 2)
	fsString := fmt.Sprintf(":union,upstreams='%s %s':", dirs[0], dirs[1])
	f, err := fs.NewFs(ctx, fsString)
	require.NoError(t, err)

	// The file only exists on the second upstream
	name := filepath.Join(dirs[1], "file.txt")
	require.NoError(t, os.WriteFile(name, []byte("content"), 0666))
	o, err := f.NewObject(ctx, "file.txt")
	require.NoError(t, err)
	require.Equal(t, int64(7), o.Size())

	// Replace it by renaming a new file of another size over it
	tmp := name + ".new"
	require.NoError(t, os.WriteFile(tmp, []byte("longer content"), 0666))
	require.NoError(t, os.Rename(tmp, name))

	refresher, ok := o.(fs.ObjectRefresher)
	require.True(t, ok)
	require.NoError(t, refresher.Refresh(ctx))
	assert.Equal(t, int64(14), o.Size())
}

// Test Refresh and the writeback in Open can run at the same time
func TestObjectRefreshWritebackRace(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("Skipping as -remote set")
	}
	ctx := context.Background()
	dirs := MakeTestDirs(t, 2)
	cacheDir, srcDir := dirs[0], dirs[1]
	fsString := fmt.Sprintf(":union,upstreams='%s:writeback %s':", cacheDir, srcDir)
	f, err := fs.NewFs(ctx, fsString)
	require.NoError(t, err)

	// The file only exists on the source upstream
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "file.txt"), []byte("content"), 0666))
	o, err := f.NewObject(ctx, "file.txt")
	require.NoError(t, err)
	refresher, ok := o.(fs.ObjectRefresher)
	require.True(t, ok)
	before := o.(*Object).Object

	start := make(chan struct{})
	var wg sync.WaitGroup
	var openErr, refreshErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		var in io.ReadCloser
		in, openErr = o.Open(ctx)
		if openErr == nil {
			openErr = in.Close()
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		refreshErr = refresher.Refresh(ctx)
	}()
	close(start)
	wg.Wait()
	assert.NoError(t, openErr)
	assert.NoError(t, refreshErr)
	assert.NotSame(t, before, o.(*Object).Object, "Open's writeback did not replace the upstream object")
}

// blockingRefresher is an upstream object whose Refresh signals that it
// has been entered, then blocks until release is closed
type blockingRefresher struct {
	fs.Object
	entered chan struct{}
	release chan struct{}
}

// Refresh blocks until release is closed
func (o *blockingRefresher) Refresh(ctx context.Context) error {
	close(o.entered)
	<-o.release
	return nil
}

// Test Refresh holds writebackMu while it refreshes the upstream object
func TestObjectRefreshHoldsWritebackLock(t *testing.T) {
	fake := &blockingRefresher{entered: make(chan struct{}), release: make(chan struct{})}
	o := &Object{Object: &upstream.Object{Object: fake}}

	done := make(chan error, 1)
	go func() { done <- o.Refresh(context.Background()) }()
	<-fake.entered
	locked := !o.writebackMu.TryLock()
	if !locked {
		o.writebackMu.Unlock()
	}
	close(fake.release)
	require.NoError(t, <-done)
	assert.True(t, locked, "Refresh must hold writebackMu while it refreshes the upstream object")
}

// Test the replacement of the upstream object in Update waits for a
// Refresh in progress
func TestObjectUpdateWaitsForRefresh(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("Skipping as -remote set")
	}
	ctx := context.Background()
	dirs := MakeTestDirs(t, 2)
	roDir, rwDir := dirs[0], dirs[1]
	fsString := fmt.Sprintf(":union,upstreams='%s:ro %s':", roDir, rwDir)
	f, err := fs.NewFs(ctx, fsString)
	require.NoError(t, err)

	// The file only exists on the read only upstream, so Update creates a
	// new object on the other upstream and replaces the upstream object
	require.NoError(t, os.WriteFile(filepath.Join(roDir, "file.txt"), []byte("content"), 0666))
	obj, err := f.NewObject(ctx, "file.txt")
	require.NoError(t, err)
	o := obj.(*Object)
	fake := &blockingRefresher{Object: o.Object.Object, entered: make(chan struct{}), release: make(chan struct{})}
	o.Object.Object = fake

	refreshDone := make(chan error, 1)
	go func() { refreshDone <- o.Refresh(ctx) }()
	<-fake.entered

	const contents = "longer content"
	src := object.NewStaticObjectInfo("file.txt", time.Now(), int64(len(contents)), true, nil, f)
	updateDone := make(chan error, 1)
	go func() { updateDone <- o.Update(ctx, bytes.NewBufferString(contents), src) }()
	var updateErr error
	updatedEarly := false
	select {
	case updateErr = <-updateDone:
		updatedEarly = true
	case <-time.After(300 * time.Millisecond):
	}

	close(fake.release)
	require.NoError(t, <-refreshDone)
	if !updatedEarly {
		updateErr = <-updateDone
	}
	assert.False(t, updatedEarly, "Update replaced the upstream object while Refresh held writebackMu")
	require.NoError(t, updateErr)
}
