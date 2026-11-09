package vfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/fs/log"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dirCreate(t *testing.T) (r *fstest.Run, vfs *VFS, dir *Dir, item fstest.Item) {
	r, vfs = newTestVFS(t)

	file1 := r.WriteObject(context.Background(), "dir/file1", "file1 contents", t1)
	r.CheckRemoteItems(t, file1)

	node, err := vfs.Stat("dir")
	require.NoError(t, err)
	require.True(t, node.IsDir())

	return r, vfs, node.(*Dir), file1
}

// TestDirLinksInvalidName checks that with --links an object called
// "...rclonelink" doesn't become a directory entry called "..", which
// would address the parent, whether it comes from a listing or from
// the cache.
func TestDirLinksInvalidName(t *testing.T) {
	opt := vfscommon.Opt
	opt.Links = true
	r, vfs := newTestVFSOpt(t, &opt)

	file1 := r.WriteObject(context.Background(), "dir/.."+fs.LinkSuffix, "target", t1)
	file2 := r.WriteObject(context.Background(), "dir/file1", "file1 contents", t1)
	r.CheckRemoteItems(t, file1, file2)

	node, err := vfs.Stat("dir")
	require.NoError(t, err)
	dir := node.(*Dir)

	checkEntries := func() {
		t.Helper()
		entries, err := dir.ReadDirAll()
		require.NoError(t, err)
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		assert.Equal(t, []string{"file1"}, names)
	}
	checkEntries()

	for _, leaf := range []string{".." + fs.LinkSuffix, "." + fs.LinkSuffix, fs.LinkSuffix} {
		dir.AddVirtual(leaf, 6, false)
	}
	checkEntries()
}

func TestDirMethods(t *testing.T) {
	_, vfs, dir, _ := dirCreate(t)

	// String
	assert.Equal(t, "dir/", dir.String())
	assert.Equal(t, "<nil *Dir>", (*Dir)(nil).String())

	// IsDir
	assert.Equal(t, true, dir.IsDir())

	// IsFile
	assert.Equal(t, false, dir.IsFile())

	// Mode
	assert.Equal(t, os.FileMode(vfs.Opt.DirPerms), dir.Mode())

	// Name
	assert.Equal(t, "dir", dir.Name())

	// Path
	assert.Equal(t, "dir", dir.Path())

	// Sys
	assert.Equal(t, nil, dir.Sys())

	// SetSys
	dir.SetSys(42)
	assert.Equal(t, 42, dir.Sys())

	// Inode
	assert.NotEqual(t, uint64(0), dir.Inode())

	// Node
	assert.Equal(t, dir, dir.Node())

	// ModTime
	assert.WithinDuration(t, t1, dir.ModTime(), 100*365*24*60*60*time.Second)

	// Size
	assert.Equal(t, int64(0), dir.Size())

	// Sync
	assert.NoError(t, dir.Sync())

	// DirEntry
	assert.Equal(t, dir.entry, dir.DirEntry())

	// VFS
	assert.Equal(t, vfs, dir.VFS())
}

func TestDirForgetAll(t *testing.T) {
	_, vfs, dir, file1 := dirCreate(t)

	// Make sure / and dir are in cache
	_, err := vfs.Stat(file1.Path)
	require.NoError(t, err)

	root, err := vfs.Root()
	require.NoError(t, err)

	// Stat should not cause a directory listing
	assert.True(t, root.read.IsZero())
	assert.True(t, dir.read.IsZero())

	_, err = root.ReadDirAll()
	require.NoError(t, err)

	assert.Equal(t, 1, len(root.items))
	assert.False(t, root.read.IsZero())

	_, err = dir.ReadDirAll()
	require.NoError(t, err)

	assert.Equal(t, 1, len(dir.items))
	assert.False(t, dir.read.IsZero())

	dir.ForgetAll()
	assert.Equal(t, 1, len(root.items))
	assert.Equal(t, 0, len(dir.items))
	assert.False(t, root.read.IsZero())
	assert.True(t, dir.read.IsZero())

	root.ForgetAll()
	assert.Equal(t, 0, len(root.items))
	assert.Equal(t, 0, len(dir.items))
	assert.True(t, root.read.IsZero())
}

func requireDirFile(t *testing.T, dir *Dir, leaf string) *File {
	t.Helper()

	node, err := dir.Stat(leaf)
	require.NoError(t, err)
	file, ok := node.(*File)
	require.True(t, ok, "node %q is %T", leaf, node)
	return file
}

func TestDirForgetAllInvokesPruner(t *testing.T) {
	r, vfs, dir, file1 := dirCreate(t)

	activeItem := r.WriteObject(context.Background(), "dir/active", "active contents", t2)
	idleItem := r.WriteObject(context.Background(), "dir/idle", "idle contents", t3)
	r.CheckRemoteItems(t, file1, activeItem, idleItem)

	_, err := dir.ReadDirAll()
	require.NoError(t, err)

	regular := requireDirFile(t, dir, "file1")
	idle := requireDirFile(t, dir, "idle")

	active := requireDirFile(t, dir, "active")
	fd, err := active.Open(os.O_WRONLY)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, fd.Close())
	})
	require.Positive(t, active.activeWriters())

	root, err := vfs.Root()
	require.NoError(t, err)

	owner1, owner2 := new(int), new(int)
	require.Nil(t, regular.Sys())
	require.Nil(t, regular.Aux(owner1))
	require.Nil(t, idle.Sys())
	require.Nil(t, idle.Aux(owner2))
	require.Nil(t, dir.Sys())
	require.Nil(t, dir.Aux(owner1))

	pruner1, pruner2 := &recordingPruner{}, &recordingPruner{}
	vfs.SetPruner(owner1, pruner1)
	vfs.SetPruner(owner2, pruner2)

	root.ForgetAll()

	calls := pruner1.callsSnapshot()
	require.Equal(t, calls, pruner2.callsSnapshot())
	require.Len(t, calls, 2)
	require.ElementsMatch(t, []Node{regular, idle}, calls[0])
	assert.NotContains(t, calls[0], active)
	require.Equal(t, []Node{dir}, calls[1])
}

func TestDirReadDirPrunesRemovedCachedEntries(t *testing.T) {
	r, vfs, dir, file1 := dirCreate(t)

	_, err := dir.ReadDirAll()
	require.NoError(t, err)

	dropped := requireDirFile(t, dir, "file1")

	owner1, owner2 := new(int), new(int)
	require.Nil(t, dropped.Sys())
	require.Nil(t, dropped.Aux(owner1))

	pruner1, pruner2 := &recordingPruner{}, &recordingPruner{}
	vfs.SetPruner(owner1, pruner1)
	vfs.SetPruner(owner2, pruner2)

	obj, err := r.Fremote.NewObject(context.Background(), file1.Path)
	require.NoError(t, err)
	require.NoError(t, obj.Remove(context.Background()))

	require.NoError(t, dir.readDir())

	calls := pruner1.callsSnapshot()
	require.Equal(t, calls, pruner2.callsSnapshot())
	require.Len(t, calls, 1, "expected one prune call for dropped prunable node, got %d", len(calls))
	require.Len(t, calls[0], 1, "expected one prune victim for dropped prunable node, got %d", len(calls[0]))
	assert.Same(t, dropped, calls[0][0], "expected refresh removal to prune the dropped cached node")
	assert.Equal(t, "dir/file1", calls[0][0].Path())
}

func TestDirReadDirInvalidatesChangedSymlinkContent(t *testing.T) {
	for _, tc := range []struct {
		name             string
		nextTarget       string
		nextModTime      time.Time
		wantInvalidation bool
	}{
		{name: "changed", nextTarget: "target-2", nextModTime: t2, wantInvalidation: true},
		{name: "unchanged", nextTarget: "target-1", nextModTime: t1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opt := vfscommon.Opt
			opt.Links = true
			opt.FastFingerprint = true
			r, vfs := newTestVFSOpt(t, &opt)

			r.WriteObject(context.Background(), "dir/link"+fs.LinkSuffix, "target-1", t1)
			node, err := vfs.Stat("dir")
			require.NoError(t, err)
			dir := node.(*Dir)
			_, err = dir.ReadDirAll()
			require.NoError(t, err)

			link := requireDirFile(t, dir, "link")
			require.True(t, link.IsSymlink())

			owner1, owner2 := new(int), new(int)
			invalidator1, invalidator2 := &recordingContentInvalidator{}, &recordingContentInvalidator{}
			vfs.SetContentInvalidator(owner1, invalidator1)
			vfs.SetContentInvalidator(owner2, invalidator2)
			r.WriteObject(context.Background(), "dir/link"+fs.LinkSuffix, tc.nextTarget, tc.nextModTime)

			require.NoError(t, dir.readDir())

			calls := invalidator1.callsSnapshot()
			require.Equal(t, calls, invalidator2.callsSnapshot())
			if tc.wantInvalidation {
				require.Equal(t, []*File{link}, calls)
			} else {
				require.Empty(t, calls)
			}

			vfs.SetContentInvalidator(owner1, nil)
			r.WriteObject(context.Background(), "dir/link"+fs.LinkSuffix, "target-3", t3)
			require.NoError(t, dir.readDir())

			require.Equal(t, calls, invalidator1.callsSnapshot())
			require.Equal(t, append(calls, link), invalidator2.callsSnapshot())
		})
	}
}

func TestDirForgetAllSkipsPrunerWhenVirtual(t *testing.T) {
	_, vfs, dir, _ := dirCreate(t)

	dir.AddVirtual("virtualFile", 17, false)
	require.True(t, dir.cleanupTimer.Stop())

	pruner := &recordingPruner{}
	vfs.SetPruner(new(int), pruner)

	hasVirtual := dir.ForgetAll()
	assert.True(t, hasVirtual)

	assert.Empty(t, pruner.callsSnapshot())

	dir.mu.RLock()
	_, found := dir.items["virtualFile"]
	itemCount := len(dir.items)
	dir.mu.RUnlock()
	assert.True(t, found)
	assert.Positive(t, itemCount)

	assert.True(t, dir.cleanupTimer.Stop())
}

func TestDirForgetPath(t *testing.T) {
	_, vfs, dir, file1 := dirCreate(t)

	// Make sure / and dir are in cache
	_, err := vfs.Stat(file1.Path)
	require.NoError(t, err)

	root, err := vfs.Root()
	require.NoError(t, err)

	// Stat should not cause a directory listing
	assert.True(t, root.read.IsZero())
	assert.True(t, dir.read.IsZero())

	_, err = root.ReadDirAll()
	require.NoError(t, err)

	assert.Equal(t, 1, len(root.items))
	assert.False(t, root.read.IsZero())

	_, err = dir.ReadDirAll()
	require.NoError(t, err)

	assert.Equal(t, 1, len(dir.items))
	assert.False(t, dir.read.IsZero())

	root.ForgetPath("dir/notfound", fs.EntryObject)
	assert.Equal(t, 1, len(root.items))
	assert.Equal(t, 1, len(dir.items))
	assert.False(t, root.read.IsZero())
	assert.True(t, dir.read.IsZero())

	root.ForgetPath("dir", fs.EntryDirectory)
	assert.Equal(t, 1, len(root.items))
	assert.Equal(t, 0, len(dir.items))
	assert.True(t, root.read.IsZero())

	root.ForgetPath("not/in/cache", fs.EntryDirectory)
	assert.Equal(t, 1, len(root.items))
	assert.Equal(t, 0, len(dir.items))
}

func TestDirWalk(t *testing.T) {
	r, vfs, _, file1 := dirCreate(t)

	file2 := r.WriteObject(context.Background(), "fil/a/b/c", "super long file", t1)
	r.CheckRemoteItems(t, file1, file2)

	root, err := vfs.Root()
	require.NoError(t, err)

	// Forget the cache since we put another object in
	root.ForgetAll()

	// Read the directories in
	_, err = vfs.Stat("dir")
	require.NoError(t, err)
	_, err = vfs.Stat("fil/a/b")
	require.NoError(t, err)
	fil, err := vfs.Stat("fil")
	require.NoError(t, err)

	var result []string
	fn := func(d *Dir) {
		result = append(result, d.path)
	}

	result = nil
	root.walk(fn)
	sort.Strings(result) // sort as there is a map traversal involved
	assert.Equal(t, []string{"", "dir", "fil", "fil/a", "fil/a/b"}, result)

	assert.Nil(t, root.cachedDir("not found"))
	if dir := root.cachedDir("dir"); assert.NotNil(t, dir) {
		result = nil
		dir.walk(fn)
		assert.Equal(t, []string{"dir"}, result)
	}
	if dir := root.cachedDir("fil"); assert.NotNil(t, dir) {
		result = nil
		dir.walk(fn)
		assert.Equal(t, []string{"fil/a/b", "fil/a", "fil"}, result)
	}
	if dir := fil.(*Dir); assert.NotNil(t, dir) {
		result = nil
		dir.walk(fn)
		assert.Equal(t, []string{"fil/a/b", "fil/a", "fil"}, result)
	}
	if dir := root.cachedDir("fil/a"); assert.NotNil(t, dir) {
		result = nil
		dir.walk(fn)
		assert.Equal(t, []string{"fil/a/b", "fil/a"}, result)
	}
	if dir := fil.(*Dir).cachedDir("a"); assert.NotNil(t, dir) {
		result = nil
		dir.walk(fn)
		assert.Equal(t, []string{"fil/a/b", "fil/a"}, result)
	}
	if dir := root.cachedDir("fil/a"); assert.NotNil(t, dir) {
		result = nil
		dir.walk(fn)
		assert.Equal(t, []string{"fil/a/b", "fil/a"}, result)
	}
	if dir := root.cachedDir("fil/a/b"); assert.NotNil(t, dir) {
		result = nil
		dir.walk(fn)
		assert.Equal(t, []string{"fil/a/b"}, result)
	}
}

func TestDirSetModTime(t *testing.T) {
	_, vfs, dir, _ := dirCreate(t)

	err := dir.SetModTime(t1)
	require.NoError(t, err)
	assert.WithinDuration(t, t1, dir.ModTime(), time.Second)

	err = dir.SetModTime(t2)
	require.NoError(t, err)
	assert.WithinDuration(t, t2, dir.ModTime(), time.Second)

	vfs.Opt.ReadOnly = true
	err = dir.SetModTime(t2)
	assert.Equal(t, EROFS, err)
}

func TestDirStat(t *testing.T) {
	_, _, dir, _ := dirCreate(t)

	node, err := dir.Stat("file1")
	require.NoError(t, err)
	_, ok := node.(*File)
	assert.True(t, ok)
	assert.Equal(t, int64(14), node.Size())
	assert.Equal(t, "file1", node.Name())

	_, err = dir.Stat("not found")
	assert.Equal(t, ENOENT, err)
}

func TestDirStatFiltered(t *testing.T) {
	tests := []struct {
		name  string
		leaf  string
		setup func(t *testing.T, r *fstest.Run, fi *filter.Filter)
	}{
		{
			name: "PathFilteredFile",
			leaf: "path-filtered",
			setup: func(t *testing.T, r *fstest.Run, fi *filter.Filter) {
				r.WriteObject(context.Background(), "path-filtered", "excluded", t1)
				require.NoError(t, fi.Add(false, "/path-filtered"))
			},
		},
		{
			name: "SizeFilteredFile",
			leaf: "size-filtered",
			setup: func(t *testing.T, r *fstest.Run, fi *filter.Filter) {
				r.WriteObject(context.Background(), "size-filtered", "too large", t1)
				fi.Opt.MaxSize = 1
			},
		},
		{
			name: "FilteredDirectory",
			leaf: "filtered-dir",
			setup: func(t *testing.T, r *fstest.Run, fi *filter.Filter) {
				r.WriteObject(context.Background(), "filtered-dir/file", "excluded", t1)
				require.NoError(t, fi.Add(false, "/filtered-dir/"))
			},
		},
		{
			name: "ExcludeIfPresent",
			leaf: "exclude-if-present",
			setup: func(t *testing.T, r *fstest.Run, fi *filter.Filter) {
				r.WriteObject(context.Background(), "exclude-if-present", "excluded", t1)
				r.WriteObject(context.Background(), ".ignore", "marker", t1)
				fi.Opt.ExcludeFile = []string{".ignore"}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := fstest.NewRun(t)
			if _, ok := r.Fremote.(fs.Stater); !ok {
				t.Skip("backend does not implement fs.Stater")
			}

			fi, err := filter.NewFilter(nil)
			require.NoError(t, err)
			test.setup(t, r, fi)

			ctx := filter.ReplaceConfig(context.Background(), fi)
			vfs := New(ctx, r.Fremote, nil)
			t.Cleanup(func() {
				cleanupVFS(t, vfs)
			})

			root, err := vfs.Root()
			require.NoError(t, err)
			require.True(t, root.read.IsZero())

			node, err := vfs.Stat(test.leaf)
			assert.Nil(t, node)
			assert.ErrorIs(t, err, ENOENT)

			root.mu.RLock()
			_, cached := root.items[test.leaf]
			root.mu.RUnlock()
			assert.False(t, cached)

			checkListing(t, root, nil)
		})
	}
}

// This lists dir and checks the listing is as expected
func checkListing(t *testing.T, dir *Dir, want []string) {
	var got []string
	nodes, err := dir.ReadDirAll()
	require.NoError(t, err)
	for _, node := range nodes {
		got = append(got, fmt.Sprintf("%s,%d,%v", node.Name(), node.Size(), node.IsDir()))
	}
	sort.Strings(got)
	assert.Equal(t, want, got)
}

func TestDirReadDirAll(t *testing.T) {
	r, vfs := newTestVFS(t)

	file1 := r.WriteObject(context.Background(), "dir/file1", "file1 contents", t1)
	file2 := r.WriteObject(context.Background(), "dir/file2", "file2- contents", t2)
	file3 := r.WriteObject(context.Background(), "dir/subdir/file3", "file3-- contents", t3)
	r.CheckRemoteItems(t, file1, file2, file3)

	node, err := vfs.Stat("dir")
	require.NoError(t, err)
	dir := node.(*Dir)

	checkListing(t, dir, []string{"file1,14,false", "file2,15,false", "subdir,0,true"})

	dir.mu.Lock()
	dir.statRead["stale"] = time.Now()
	beforePtr := fmt.Sprintf("%p", dir.statRead)
	dir.read = time.Time{}
	dir.mu.Unlock()

	checkListing(t, dir, []string{"file1,14,false", "file2,15,false", "subdir,0,true"})

	dir.mu.RLock()
	_, stalePresent := dir.statRead["stale"]
	assert.Equal(t, beforePtr, fmt.Sprintf("%p", dir.statRead))
	assert.False(t, stalePresent, "expected refresh to clear cached stat timestamps")
	assert.Empty(t, dir.statRead, "expected statRead to be empty after directory refresh")
	dir.mu.RUnlock()

	node, err = vfs.Stat("")
	require.NoError(t, err)
	root := node.(*Dir)

	checkListing(t, root, []string{"dir,0,true"})

	node, err = vfs.Stat("dir/subdir")
	require.NoError(t, err)
	subdir := node.(*Dir)

	checkListing(t, subdir, []string{"file3,16,false"})

	t.Run("Virtual", func(t *testing.T) {
		// Add some virtual entries and check what happens
		dir.AddVirtual("virtualFile", 17, false)
		dir.AddVirtual("virtualDir", 0, true)
		// Remove some existing entries
		dir.DelVirtual("file2")
		dir.DelVirtual("subdir")

		checkListing(t, dir, []string{"file1,14,false", "virtualDir,0,true", "virtualFile,17,false"})

		// Now action the deletes and uploads
		_ = r.WriteObject(context.Background(), "dir/virtualFile", "virtualFile contents", t1)
		_ = r.WriteObject(context.Background(), "dir/virtualDir/testFile", "testFile contents", t1)
		o, err := r.Fremote.NewObject(context.Background(), "dir/file2")
		require.NoError(t, err)
		require.NoError(t, o.Remove(context.Background()))
		require.NoError(t, operations.Purge(context.Background(), r.Fremote, "dir/subdir"))

		// Force a directory reload...
		dir.invalidateDir("dir")

		checkListing(t, dir, []string{"file1,14,false", "virtualDir,0,true", "virtualFile,20,false"})

		// check no virtuals left
		dir.mu.Lock()
		assert.Nil(t, dir.virtual)
		dir.mu.Unlock()

		// Add some virtual entries and check what happens
		dir.AddVirtual("virtualFile2", 100, false)
		dir.AddVirtual("virtualDir2", 0, true)
		// Remove some existing entries
		dir.DelVirtual("file1")

		checkListing(t, dir, []string{"virtualDir,0,true", "virtualDir2,0,true", "virtualFile,20,false", "virtualFile2,100,false"})

		// Force a directory reload...
		dir.invalidateDir("dir")

		want := []string{"file1,14,false", "virtualDir,0,true", "virtualDir2,0,true", "virtualFile,20,false", "virtualFile2,100,false"}
		features := r.Fremote.Features()
		if features.CanHaveEmptyDirectories {
			// snip out virtualDir2 which will only be present if can't have empty dirs
			want = slices.Delete(want, 2, 3)
		}
		checkListing(t, dir, want)

		// Check that forgetting the root doesn't invalidate the virtual entries
		root.ForgetAll()

		checkListing(t, dir, want)
	})
}

func TestDirOpen(t *testing.T) {
	_, _, dir, _ := dirCreate(t)

	fd, err := dir.Open(os.O_RDONLY)
	require.NoError(t, err)
	_, ok := fd.(*DirHandle)
	assert.True(t, ok)
	require.NoError(t, fd.Close())

	_, err = dir.Open(os.O_WRONLY)
	assert.Equal(t, EPERM, err)
}

func TestDirCreate(t *testing.T) {
	_, vfs, dir, _ := dirCreate(t)

	origModTime := dir.ModTime()
	time.Sleep(100 * time.Millisecond) // for low rez Windows timers
	file, err := dir.Create("potato", os.O_WRONLY|os.O_CREATE)
	require.NoError(t, err)
	assert.Equal(t, int64(0), file.Size())
	assert.True(t, dir.ModTime().After(origModTime))

	fd, err := file.Open(os.O_WRONLY | os.O_CREATE)
	require.NoError(t, err)

	// FIXME Note that this fails with the current implementation
	// until the file has been opened.

	// file2, err := vfs.Stat("dir/potato")
	// require.NoError(t, err)
	// assert.Equal(t, file, file2)

	n, err := fd.Write([]byte("hello"))
	require.NoError(t, err)
	assert.Equal(t, 5, n)

	require.NoError(t, fd.Close())

	file2, err := vfs.Stat("dir/potato")
	require.NoError(t, err)
	assert.Equal(t, int64(5), file2.Size())

	// Try creating the file again - make sure we get the same file node
	file3, err := dir.Create("potato", os.O_RDWR|os.O_CREATE)
	require.NoError(t, err)
	assert.Equal(t, int64(5), file3.Size())
	assert.Equal(t, fmt.Sprintf("%p", file), fmt.Sprintf("%p", file3), "didn't return same node")

	// Test read only fs creating new
	vfs.Opt.ReadOnly = true
	_, err = dir.Create("sausage", os.O_WRONLY|os.O_CREATE)
	assert.Equal(t, EROFS, err)
}

func TestDirMkdir(t *testing.T) {
	r, vfs, dir, file1 := dirCreate(t)

	_, err := dir.Mkdir("file1")
	assert.Error(t, err)

	origModTime := dir.ModTime()
	time.Sleep(100 * time.Millisecond) // for low rez Windows timers
	sub, err := dir.Mkdir("sub")
	assert.NoError(t, err)
	assert.True(t, dir.ModTime().After(origModTime))

	// check the vfs
	checkListing(t, dir, []string{"file1,14,false", "sub,0,true"})
	checkListing(t, sub, []string(nil))

	// check the underlying r.Fremote
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{file1}, []string{"dir", "dir/sub"}, r.Fremote.Precision())

	vfs.Opt.ReadOnly = true
	_, err = dir.Mkdir("sausage")
	assert.Equal(t, EROFS, err)
}

func TestDirMkdirSub(t *testing.T) {
	r, vfs, dir, file1 := dirCreate(t)

	_, err := dir.Mkdir("file1")
	assert.Error(t, err)

	sub, err := dir.Mkdir("sub")
	assert.NoError(t, err)

	subsub, err := sub.Mkdir("subsub")
	assert.NoError(t, err)

	// check the vfs
	checkListing(t, dir, []string{"file1,14,false", "sub,0,true"})
	checkListing(t, sub, []string{"subsub,0,true"})
	checkListing(t, subsub, []string(nil))

	// check the underlying r.Fremote
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{file1}, []string{"dir", "dir/sub", "dir/sub/subsub"}, r.Fremote.Precision())

	vfs.Opt.ReadOnly = true
	_, err = dir.Mkdir("sausage")
	assert.Equal(t, EROFS, err)
}

// TestDirUnsafeName checks that a name which isn't a single safe path
// element is refused by everything which creates a node, so it can't
// build a path outside the directory. At the root path.Join("", "..")
// preserves the "..", so this would otherwise make a node whose path is
// outside the VFS root.
func TestDirUnsafeName(t *testing.T) {
	r, vfs, dir, file1 := dirCreate(t)

	root, err := vfs.Root()
	require.NoError(t, err)

	for _, d := range []*Dir{root, dir} {
		for _, name := range []string{"", ".", "..", "sub/dir", "../escape", "escape/.."} {
			t.Run(fmt.Sprintf("%q in %q", name, d.Path()), func(t *testing.T) {
				_, err := d.Mkdir(name)
				assert.Equal(t, EINVAL, err, "Mkdir")

				_, err = d.Create(name, os.O_WRONLY|os.O_CREATE)
				assert.Equal(t, EINVAL, err, "Create")

				err = dir.Rename("file1", name, d)
				assert.Equal(t, EINVAL, err, "Rename")

				// The source name is only looked up so isn't found
				err = d.Rename(name, "renamed", dir)
				assert.Equal(t, ENOENT, err, "Rename source")
			})
		}
	}

	// such a name can't be looked up either
	_, err = vfs.Stat("..")
	assert.Equal(t, ENOENT, err)
	_, err = vfs.Stat("../escape")
	assert.Equal(t, ENOENT, err)

	// check nothing was made in the vfs or the underlying r.Fremote
	checkListing(t, root, []string{"dir,0,true"})
	checkListing(t, dir, []string{"file1,14,false"})
	r.CheckRemoteItems(t, file1)
}

func TestDirRemove(t *testing.T) {
	r, vfs, dir, _ := dirCreate(t)

	// check directory is there
	node, err := vfs.Stat("dir")
	require.NoError(t, err)
	assert.True(t, node.IsDir())

	err = dir.Remove()
	assert.Equal(t, ENOTEMPTY, err)

	// Delete the sub file
	node, err = vfs.Stat("dir/file1")
	require.NoError(t, err)
	err = node.Remove()
	require.NoError(t, err)

	// Remove the now empty directory
	err = dir.Remove()
	require.NoError(t, err)

	// check directory is not there
	_, err = vfs.Stat("dir")
	assert.Equal(t, ENOENT, err)

	// check the vfs
	root, err := vfs.Root()
	require.NoError(t, err)
	checkListing(t, root, []string(nil))

	// check the underlying r.Fremote
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{}, []string{}, r.Fremote.Precision())

	// read only check
	vfs.Opt.ReadOnly = true
	err = dir.Remove()
	assert.Equal(t, EROFS, err)
}

// Removing a directory leaves no virtual entries counted in its parent, so the
// parent can still forget its cache.
func TestDirRemoveVirtuals(t *testing.T) {
	_, vfs, dir, _ := dirCreate(t)
	root, err := vfs.Root()
	require.NoError(t, err)

	// Remove the directory's contents and then the directory, before a
	// listing has confirmed the contents are gone.
	require.NoError(t, dir.RemoveName("file1"))
	require.NoError(t, root.RemoveName("dir"))

	assert.False(t, root.ForgetAll(), "root holds virtual entries after rmdir")

	dir.ForgetAll()
	assert.False(t, root.ForgetAll(), "root holds virtual entries after the removed dir is forgotten")
}

func TestDirRemoveAll(t *testing.T) {
	r, vfs, dir, _ := dirCreate(t)

	// Remove the directory and contents
	err := dir.RemoveAll()
	require.NoError(t, err)

	// check the vfs
	root, err := vfs.Root()
	require.NoError(t, err)
	checkListing(t, root, []string(nil))

	// check the underlying r.Fremote
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{}, []string{}, r.Fremote.Precision())

	// read only check
	vfs.Opt.ReadOnly = true
	err = dir.RemoveAll()
	assert.Equal(t, EROFS, err)
}

func TestDirRemoveName(t *testing.T) {
	r, vfs, dir, _ := dirCreate(t)

	origModTime := dir.ModTime()
	time.Sleep(100 * time.Millisecond) // for low rez Windows timers
	err := dir.RemoveName("file1")
	require.NoError(t, err)
	assert.True(t, dir.ModTime().After(origModTime))
	checkListing(t, dir, []string(nil))
	root, err := vfs.Root()
	require.NoError(t, err)
	checkListing(t, root, []string{"dir,0,true"})

	// check the underlying r.Fremote
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{}, []string{"dir"}, r.Fremote.Precision())

	// read only check
	vfs.Opt.ReadOnly = true
	err = dir.RemoveName("potato")
	assert.Equal(t, EROFS, err)
}

func TestDirRename(t *testing.T) {
	r, vfs, dir, file1 := dirCreate(t)

	features := r.Fremote.Features()
	if features.DirMove == nil && features.Move == nil && features.Copy == nil {
		t.Skip("can't rename directories")
	}

	file3 := r.WriteObject(context.Background(), "dir/file3", "file3 contents!", t1)
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{file1, file3}, []string{"dir"}, r.Fremote.Precision())

	root, err := vfs.Root()
	require.NoError(t, err)

	err = dir.Rename("not found", "tuba", dir)
	assert.Equal(t, ENOENT, err)

	// Rename a directory
	err = root.Rename("dir", "dir2", root)
	assert.NoError(t, err)
	checkListing(t, root, []string{"dir2,0,true"})
	checkListing(t, dir, []string{"file1,14,false", "file3,15,false"})

	// check the underlying r.Fremote
	file1.Path = "dir2/file1"
	file3.Path = "dir2/file3"
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{file1, file3}, []string{"dir2"}, r.Fremote.Precision())

	// refetch dir
	node, err := vfs.Stat("dir2")
	assert.NoError(t, err)
	dir = node.(*Dir)

	// Rename a file
	origModTime := dir.ModTime()
	time.Sleep(100 * time.Millisecond) // for low rez Windows timers
	err = dir.Rename("file1", "file2", root)
	assert.NoError(t, err)
	assert.True(t, dir.ModTime().After(origModTime))
	checkListing(t, root, []string{"dir2,0,true", "file2,14,false"})
	checkListing(t, dir, []string{"file3,15,false"})

	// check the underlying r.Fremote
	file1.Path = "file2"
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{file1, file3}, []string{"dir2"}, r.Fremote.Precision())

	// Rename a file on top of another file
	err = root.Rename("file2", "file3", dir)
	assert.NoError(t, err)
	checkListing(t, root, []string{"dir2,0,true"})
	checkListing(t, dir, []string{"file3,14,false"})

	// check the underlying r.Fremote
	file1.Path = "dir2/file3"
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{file1}, []string{"dir2"}, r.Fremote.Precision())

	// rename an empty directory
	_, err = root.Mkdir("empty directory")
	assert.NoError(t, err)
	checkListing(t, root, []string{
		"dir2,0,true",
		"empty directory,0,true",
	})
	err = root.Rename("empty directory", "renamed empty directory", root)
	assert.NoError(t, err)
	checkListing(t, root, []string{
		"dir2,0,true",
		"renamed empty directory,0,true",
	})
	// ...we don't check the underlying f.Fremote because on
	// bucket-based remotes the directory won't be there

	// read only check
	vfs.Opt.ReadOnly = true
	err = dir.Rename("potato", "tuba", dir)
	assert.Equal(t, EROFS, err)

	// Rename a dir, check that key was correctly renamed in dir.parent.items
	vfs.Opt.ReadOnly = false
	_, ok := dir.parent.items["dir2"]
	assert.True(t, ok, "dir.parent.items should have 'dir2' key before rename")
	_, ok = dir.parent.items["dir3"]
	assert.False(t, ok, "dir.parent.items should not have 'dir3' key before rename")
	dir.renameTree("dir3") // rename dir2 to dir3
	_, ok = dir.parent.items["dir2"]
	assert.False(t, ok, "dir.parent.items should not have 'dir2' key after rename")
	d, ok := dir.parent.items["dir3"]
	assert.True(t, ok, fmt.Sprintf("expected to find 'dir3' key in dir.parent.items after rename, got %v", dir.parent.items))
	assert.Equal(t, dir, d, `expected renamed dir to match value of dir.parent.items["dir3"]`)
}

func TestDirStructSize(t *testing.T) {
	t.Logf("Dir struct has size %d bytes", unsafe.Sizeof(Dir{}))
}

// Check that open files appear in the directory listing properly after a forget
func TestDirFileOpen(t *testing.T) {
	_, vfs, dir, _ := dirCreate(t)

	assert.False(t, dir.hasVirtual())
	assert.False(t, dir.parent.hasVirtual())

	_, err := dir.Mkdir("sub")
	require.NoError(t, err)

	assert.True(t, dir.hasVirtual())
	assert.True(t, dir.parent.hasVirtual())

	fd0, err := vfs.Create("dir/sub/file0")
	require.NoError(t, err)
	_, err = fd0.Write([]byte("hello"))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, fd0.Close())
	}()

	fd2, err := vfs.Create("dir/sub/file2")
	require.NoError(t, err)
	_, err = fd2.Write([]byte("hello world!"))
	require.NoError(t, err)
	require.NoError(t, fd2.Close())
	assert.True(t, dir.hasVirtual())

	assert.True(t, dir.hasVirtual())
	assert.True(t, dir.parent.hasVirtual())

	// Now forget the directory
	hasVirtual := dir.parent.ForgetAll()
	assert.True(t, hasVirtual)

	assert.True(t, dir.hasVirtual())
	assert.True(t, dir.parent.hasVirtual())

	// Check the files can still be found
	fi, err := vfs.Stat("dir/sub/file0")
	require.NoError(t, err)
	assert.Equal(t, int64(5), fi.Size())

	fi, err = vfs.Stat("dir/sub/file2")
	require.NoError(t, err)
	assert.Equal(t, int64(12), fi.Size())
}

func TestDirEntryModTimeInvalidation(t *testing.T) {
	r, vfs := newTestVFS(t)
	features := r.Fremote.Features()
	if !features.DirModTimeUpdatesOnWrite {
		t.Skip("Need DirModTimeUpdatesOnWrite")
	}
	if features.IsLocal && runtime.GOOS == "windows" {
		t.Skip("dirent modtime is unreliable on Windows filesystems")
	}

	r.WriteObject(context.Background(), "dir/file1", "file1 contents", t1)

	// Read the modtime of the directory fresh
	vfs.FlushDirCache()
	node, err := vfs.Stat("dir")
	require.NoError(t, err)
	modTime1 := node.(*Dir).DirEntry().ModTime(context.Background())

	// Wait some time (we wait for Precision+10%), then write another file
	// which should update the ModTime of the directory.
	prec := (11 * vfs.f.Precision()) / 10
	time.Sleep(max(100*time.Millisecond, prec))
	r.WriteObject(context.Background(), "dir/file2", "file2 contents", t2)

	// Read the modtime of the directory fresh again - it should have changed
	vfs.FlushDirCache()
	node2, err := vfs.Stat("dir")
	require.NoError(t, err)
	modTime2 := node2.(*Dir).DirEntry().ModTime(context.Background())

	// ModTime of directory must be different after second file was written.
	if modTime1.Equal(modTime2) {
		t.Error("ModTime not invalidated")
	}
}

func TestDirMetadataExtension(t *testing.T) {
	r, vfs, dir, _ := dirCreate(t)
	root, err := vfs.Root()
	require.NoError(t, err)
	features := r.Fremote.Features()

	checkListing(t, dir, []string{"file1,14,false"})
	checkListing(t, root, []string{"dir,0,true"})

	node, err := vfs.Stat("dir/file1")
	require.NoError(t, err)
	require.True(t, node.IsFile())

	node, err = vfs.Stat("dir")
	require.NoError(t, err)
	require.True(t, node.IsDir())

	// Check metadata files do not exist
	_, err = vfs.Stat("dir/file1.metadata")
	require.Error(t, err, ENOENT)
	_, err = vfs.Stat("dir.metadata")
	require.Error(t, err, ENOENT)

	// Configure metadata extension
	vfs.Opt.MetadataExtension = ".metadata"

	// Check metadata for file does exist
	node, err = vfs.Stat("dir/file1.metadata")
	require.NoError(t, err)
	require.True(t, node.IsFile())
	size := node.Size()
	assert.Greater(t, size, int64(1))
	modTime := node.ModTime()

	// ...and is now in the listing
	checkListing(t, dir, []string{"file1,14,false", fmt.Sprintf("file1.metadata,%d,false", size)})

	// ...and is a JSON blob with correct "mtime" key
	blob, err := vfs.ReadFile("dir/file1.metadata")
	require.NoError(t, err)
	var metadata map[string]string
	err = json.Unmarshal(blob, &metadata)
	require.NoError(t, err)
	if features.ReadMetadata {
		assert.Equal(t, modTime.Format(time.RFC3339Nano), metadata["mtime"])
	}

	// Check metadata for dir does exist
	node, err = vfs.Stat("dir.metadata")
	require.NoError(t, err)
	require.True(t, node.IsFile())
	size = node.Size()
	assert.Greater(t, size, int64(1))
	modTime = node.ModTime()

	// ...and is now in the listing
	checkListing(t, root, []string{"dir,0,true", fmt.Sprintf("dir.metadata,%d,false", size)})

	// ...and is a JSON blob with correct "mtime" key
	blob, err = vfs.ReadFile("dir.metadata")
	require.NoError(t, err)
	clear(metadata)
	err = json.Unmarshal(blob, &metadata)
	require.NoError(t, err)
	if features.ReadDirMetadata {
		assert.Equal(t, modTime.Format(time.RFC3339Nano), metadata["mtime"])
	}

	// Check metadata for a file being written, which has no object
	// yet, exists and is empty
	fd, err := vfs.OpenFile("dir/newfile", os.O_WRONLY|os.O_CREATE, 0666)
	require.NoError(t, err)
	node, err = vfs.Stat("dir/newfile.metadata")
	require.NoError(t, err)
	require.True(t, node.IsFile())
	blob, err = vfs.ReadFile("dir/newfile.metadata")
	require.NoError(t, err)
	assert.Equal(t, "{}", string(blob))
	err = fd.Close()
	if !errors.Is(err, fs.ErrorCantUploadEmptyFiles) {
		require.NoError(t, err)
	}
}

// Check that renaming a directory leaves its parent's directory entries alone,
// so it can't corrupt the parent's map while the parent is iterating it.
func TestDirRenameParentEntries(t *testing.T) {
	_, vfs := newTestVFS(t)

	root, err := vfs.Root()
	require.NoError(t, err)
	dir, err := root.Mkdir("dir")
	require.NoError(t, err)

	// Hold the root's read lock, as ForgetAll and ReadDirAll do while they
	// iterate the root's entries, and rename the directory underneath it.
	root.mu.RLock()
	defer root.mu.RUnlock()
	before := slices.Sorted(maps.Keys(root.items))

	done := make(chan struct{})
	go func() {
		defer close(done)
		dir.rename(root, fs.NewDir("dir2", t1))
	}()
	<-done

	assert.Equal(t, before, slices.Sorted(maps.Keys(root.items)))
}

// TestDirModTimeRace checks that re-reading a parent's entries doesn't
// race with reading the modification time of a child directory.
func TestDirModTimeRace(t *testing.T) {
	_, _, dir, _ := dirCreate(t)
	root := dir.parent
	require.NotNil(t, root)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = dir.ModTime()
			}
		}
	}()
	for range 2000 {
		entries := fs.DirEntries{fs.NewDir("dir", time.Now())}
		root.mu.Lock()
		_, _, err := root._readDirFromEntries(entries, nil, time.Now(), false, false)
		root.mu.Unlock()
		require.NoError(t, err)
	}
	close(stop)
	wg.Wait()
}

type linksTestStater struct {
	fs.Fs
	calls int
}

func (f *linksTestStater) Stat(ctx context.Context, dir, leaf string) (fs.DirEntry, error) {
	f.calls++
	return f.Fs.(fs.Stater).Stat(ctx, dir, leaf)
}

func TestDirLinksInvalidNameStat(t *testing.T) {
	for _, leaf := range []string{fs.LinkSuffix, "." + fs.LinkSuffix, ".." + fs.LinkSuffix} {
		t.Run(leaf, func(t *testing.T) {
			r := fstest.NewRun(t)
			if _, ok := r.Fremote.(fs.Stater); !ok {
				t.Skip("backend does not implement fs.Stater")
			}
			r.WriteObject(context.Background(), leaf, "target", t1)
			wrapped := &linksTestStater{Fs: r.Fremote}
			opt := vfscommon.Opt
			opt.Links = true
			v := New(context.Background(), wrapped, &opt)
			t.Cleanup(func() { cleanupVFS(t, v) })
			root, err := v.Root()
			require.NoError(t, err)
			assert.True(t, root._stat(leaf))
			assert.Equal(t, 1, wrapped.calls)
			root.mu.RLock()
			assert.Empty(t, root.items, "invalid translated names must not enter the directory cache")
			assert.True(t, root.read.IsZero(), "single-file stat must not list the directory")
			root.mu.RUnlock()
		})
	}
}

// peekDirGeneration returns the generation of dir without listing it
func peekDirGeneration(dir *Dir) uint64 {
	dir.mu.RLock()
	defer dir.mu.RUnlock()
	return dir.generation
}

// skipIfNoRename skips the test if the remote can't rename files
func skipIfNoRename(t *testing.T, r *fstest.Run) {
	t.Helper()
	features := r.Fremote.Features()
	if features.Move == nil && features.Copy == nil {
		t.Skip("can't rename files")
	}
}

// requireDirGenerationChanged runs f and checks it changes the generation of dir
func requireDirGenerationChanged(t *testing.T, dir *Dir, what string, f func()) {
	t.Helper()
	before := peekDirGeneration(dir)
	f()
	require.NotEqual(t, before, peekDirGeneration(dir), "generation should change: %s", what)
}

// requireDirGenerationUnchanged runs f and checks it leaves the generation of dir alone
func requireDirGenerationUnchanged(t *testing.T, dir *Dir, what string, f func()) {
	t.Helper()
	before := peekDirGeneration(dir)
	f()
	require.Equal(t, before, peekDirGeneration(dir), "generation should not change: %s", what)
}

func TestDirGenerationStable(t *testing.T) {
	_, _, dir, _ := dirCreate(t)

	g1, err := dir.Generation()
	require.NoError(t, err)
	g2, err := dir.Generation()
	require.NoError(t, err)
	assert.Equal(t, g1, g2)

	require.NoError(t, dir.readDir())
	g3, err := dir.Generation()
	require.NoError(t, err)
	assert.Equal(t, g1, g3)

	names, g4, err := MapReadDirGeneration(dir, func(leaf string, _ Node) (string, error) { return leaf, nil }, 0)
	require.NoError(t, err)
	assert.Equal(t, []string{"file1"}, names)
	assert.Equal(t, g3, g4)
}

func TestDirGenerationVirtual(t *testing.T) {
	_, _, dir, _ := dirCreate(t)
	require.NoError(t, dir.readDir())

	requireDirGenerationChanged(t, dir, "AddVirtual of a new name", func() {
		dir.AddVirtual("new", 1, false)
	})
	requireDirGenerationUnchanged(t, dir, "AddVirtual of an existing name", func() {
		dir.AddVirtual("new", 1, false)
	})
	requireDirGenerationChanged(t, dir, "DelVirtual of a present name", func() {
		dir.DelVirtual("new")
	})
	dir.mu.RLock()
	node := dir.items["file1"]
	dir.mu.RUnlock()
	require.NotNil(t, node)
	requireDirGenerationUnchanged(t, dir, "addObject of the node already stored", func() {
		dir.addObject(node)
	})
}

func TestDirGenerationLinkFlip(t *testing.T) {
	opt := vfscommon.Opt
	opt.Links = true
	r, vfs := newTestVFSOpt(t, &opt)
	ctx := context.Background()

	r.WriteObject(ctx, "dir/x"+fs.LinkSuffix, "target", t1)
	node, err := vfs.Stat("dir")
	require.NoError(t, err)
	dir := node.(*Dir)
	require.NoError(t, dir.readDir())

	// Replace the link with a regular file of the same name
	obj, err := r.Fremote.NewObject(ctx, "dir/x"+fs.LinkSuffix)
	require.NoError(t, err)
	require.NoError(t, obj.Remove(ctx))
	r.WriteObject(ctx, "dir/x", "regular", t1)
	requireDirGenerationChanged(t, dir, "link replaced by a regular file", func() {
		require.NoError(t, dir.readDir())
	})

	// Overwrite the regular file with a new size
	r.WriteObject(ctx, "dir/x", "regular with a new size", t2)
	requireDirGenerationUnchanged(t, dir, "same name, same type, new size", func() {
		require.NoError(t, dir.readDir())
	})
}

func TestDirGenerationRename(t *testing.T) {
	r, vfs, dir, _ := dirCreate(t)
	skipIfNoRename(t, r)
	ctx := context.Background()

	r.WriteObject(ctx, "dir/file3", "file3 contents!", t1)
	root, err := vfs.Root()
	require.NoError(t, err)
	dir2, err := root.Mkdir("dir2")
	require.NoError(t, err)
	require.NoError(t, dir.readDir())
	require.NoError(t, dir2.readDir())

	dirBefore, dir2Before := peekDirGeneration(dir), peekDirGeneration(dir2)
	require.NoError(t, dir.Rename("file1", "file2", dir2))
	require.NotEqual(t, dirBefore, peekDirGeneration(dir), "source parent should change")
	require.NotEqual(t, dir2Before, peekDirGeneration(dir2), "destination parent should change")

	// Rename onto an existing name
	dirBefore, dir2Before = peekDirGeneration(dir), peekDirGeneration(dir2)
	require.NoError(t, dir.Rename("file3", "file2", dir2))
	require.NotEqual(t, dirBefore, peekDirGeneration(dir), "source parent should change")
	require.NotEqual(t, dir2Before, peekDirGeneration(dir2), "destination should change when a name is replaced")
}

func TestDirGenerationForgetAll(t *testing.T) {
	_, _, dir, _ := dirCreate(t)
	require.NoError(t, dir.readDir())
	require.NotEmpty(t, dir.items)

	requireDirGenerationChanged(t, dir, "ForgetAll with items", func() {
		dir.ForgetAll()
	})
	assert.Empty(t, dir.items)

	// With a virtual entry nothing is cleared
	require.NoError(t, dir.readDir())
	dir.AddVirtual("virtual", 1, false)
	requireDirGenerationUnchanged(t, dir, "ForgetAll with a virtual entry", func() {
		dir.ForgetAll()
	})
	assert.Len(t, dir.items, 2)
}

func TestDirGenerationRemoved(t *testing.T) {
	r, _, dir, _ := dirCreate(t)
	ctx := context.Background()
	r.WriteObject(ctx, "dir/file2", "file2 contents", t1)
	require.NoError(t, dir.readDir())

	obj, err := r.Fremote.NewObject(ctx, "dir/file1")
	require.NoError(t, err)
	require.NoError(t, obj.Remove(ctx))
	requireDirGenerationChanged(t, dir, "object removed from the backend", func() {
		require.NoError(t, dir.readDir())
	})
}

func TestDirGenerationStat(t *testing.T) {
	r, _, dir, _ := dirCreate(t)
	if _, ok := r.Fremote.(fs.Stater); !ok {
		t.Skip("backend does not implement fs.Stater")
	}
	ctx := context.Background()

	// The directory is stale so a stat goes to the backend
	r.WriteObject(ctx, "dir/new", "new contents", t1)
	requireDirGenerationChanged(t, dir, "Stat of a name written to the backend", func() {
		_, err := dir.Stat("new")
		require.NoError(t, err)
	})

	// List the directory, make it stale again, and stat a missing name
	require.NoError(t, dir.readDir())
	dir.mu.Lock()
	dir.read = time.Time{}
	dir.mu.Unlock()
	requireDirGenerationUnchanged(t, dir, "Stat of a name absent from the backend", func() {
		_, err := dir.Stat("absent")
		assert.Equal(t, ENOENT, err)
	})
}

func TestDirGenerationRebuiltDir(t *testing.T) {
	_, vfs, dir, _ := dirCreate(t)
	root, err := vfs.Root()
	require.NoError(t, err)
	before := peekDirGeneration(dir)

	root.ForgetAll()
	node, err := vfs.Stat("dir")
	require.NoError(t, err)
	rebuilt := node.(*Dir)
	require.NotSame(t, dir, rebuilt)
	assert.NotEqual(t, before, peekDirGeneration(rebuilt), "a rebuilt Dir should not repeat a generation")
}

// A rename writes f.leaf before the backend move. The published name
// is the map key, so a listing must not show it, and it must not
// change the generation.
func TestDirGenerationRenameInProgress(t *testing.T) {
	r, vfs := newTestVFS(t)
	ctx := context.Background()
	r.WriteObject(ctx, "dir/a", "a contents", t1)
	r.WriteObject(ctx, "dir/m", "m contents", t1)
	node, err := vfs.Stat("dir")
	require.NoError(t, err)
	dir := node.(*Dir)
	require.NoError(t, dir.readDir())

	leaves := func(convert func(leaf string, node Node) (string, error)) ([]string, uint64) {
		t.Helper()
		names, generation, err := MapReadDirGeneration(dir, convert, 0)
		require.NoError(t, err)
		slices.Sort(names)
		return names, generation
	}
	byKey := func(leaf string, _ Node) (string, error) { return leaf, nil }

	_, before := leaves(byKey)

	dir.mu.RLock()
	f := dir.items["a"].(*File)
	dir.mu.RUnlock()
	f.mu.Lock()
	f.leaf = "z"
	f.mu.Unlock()

	names, after := leaves(byKey)
	assert.Equal(t, []string{"a", "m"}, names)
	assert.Equal(t, before, after)

	byName, err := MapReadDir(dir, func(n Node) (string, error) { return n.Name(), nil }, 0)
	require.NoError(t, err)
	slices.Sort(byName)
	assert.Equal(t, []string{"m", "z"}, byName)
}

func TestDirGenerationDelayedRename(t *testing.T) {
	opt := vfscommon.Opt
	opt.Links = true
	r, vfs := newTestVFSOpt(t, &opt)
	skipIfNoRename(t, r)
	ctx := context.Background()

	r.WriteObject(ctx, "dir/file1", "file1 contents", t1)
	node, err := vfs.Stat("dir")
	require.NoError(t, err)
	dir := node.(*Dir)
	require.NoError(t, dir.readDir())

	// With the cache off the rename waits until the writer closes
	fd, err := vfs.OpenFile("dir/x", os.O_WRONLY|os.O_CREATE, 0666)
	require.NoError(t, err)
	_, err = fd.Write([]byte("x contents"))
	require.NoError(t, err)
	require.NoError(t, dir.Rename("x", "y"+fs.LinkSuffix, dir))

	requireDirGenerationChanged(t, dir, "delayed rename to a link name runs on close", func() {
		require.NoError(t, fd.Close())
	})
}

func TestDirGenerationUploadLinkFlip(t *testing.T) {
	opt := vfscommon.Opt
	opt.Links = true
	opt.CacheMode = vfscommon.CacheModeWrites
	opt.WriteBack = 0
	r, vfs := newTestVFSOpt(t, &opt)
	skipIfNoRename(t, r)
	ctx := context.Background()

	r.WriteObject(ctx, "dir/file1", "file1 contents", t1)
	node, err := vfs.Stat("dir")
	require.NoError(t, err)
	dir := node.(*Dir)
	require.NoError(t, dir.readDir())

	// With the write cache the rename runs at once, before any object exists
	fd, err := vfs.OpenFile("dir/x", os.O_WRONLY|os.O_CREATE, 0666)
	require.NoError(t, err)
	_, err = fd.Write([]byte("x contents"))
	require.NoError(t, err)
	require.NoError(t, dir.Rename("x", "y"+fs.LinkSuffix, dir))

	requireDirGenerationChanged(t, dir, "upload of a link name sets the link flag", func() {
		require.NoError(t, fd.Close())
	})
}

// dirNames returns the names in the listing of dir.
func dirNames(t *testing.T, dir *Dir) []string {
	t.Helper()
	items, err := dir.ReadDirAll()
	require.NoError(t, err)
	names := make([]string, 0, len(items))
	for _, item := range items {
		names = append(names, item.Name())
	}
	return names
}

// A per-directory forget of a directory with a pending write must make
// its listing stale and keep the pending entry.
func TestDirForgetPathPendingWrite(t *testing.T) {
	r, v, dir, _ := dirCreate(t)
	v.Opt.DirCacheTime = fs.Duration(time.Hour)
	_, err := dir.ReadDirAll()
	require.NoError(t, err)
	dir.AddVirtual("pending", 17, false)
	r.WriteObject(context.Background(), "dir/external", "new", time.Now())
	root, err := v.Root()
	require.NoError(t, err)

	root.ForgetPath("dir", fs.EntryDirectory)

	names := dirNames(t, dir)
	require.Contains(t, names, "external", "forget kept a stale listing beside a pending write")
	require.Contains(t, names, "pending")
}

// A forget below a path that is not cached must make the nearest cached
// ancestor stale, as its listing can hide the new hierarchy.
func TestDirForgetPathNewHierarchy(t *testing.T) {
	ctx := context.Background()

	t.Run("NotCached", func(t *testing.T) {
		r := fstest.NewRun(t)
		r.WriteObject(ctx, "existing/file", "old", time.Now())
		root := cNewRoot(t, r.Fremote, nil)
		_, err := root.ReadDirAll()
		require.NoError(t, err)
		r.WriteObject(ctx, "links/batch/Title/file", "new", time.Now())

		root.ForgetPath("links/batch/Title", fs.EntryDirectory)

		require.Contains(t, dirNames(t, root), "links", "new hierarchy remains hidden behind a cached ancestor")
	})

	t.Run("ParentCached", func(t *testing.T) {
		r := fstest.NewRun(t)
		r.WriteObject(ctx, "a/b/file", "old", time.Now())
		root := cNewRoot(t, r.Fremote, nil)
		a, err := root.Stat("a")
		require.NoError(t, err)
		aDir := a.(*Dir)
		b, err := aDir.Stat("b")
		require.NoError(t, err)
		bDir := b.(*Dir)
		_, err = aDir.ReadDirAll()
		require.NoError(t, err)
		_, err = bDir.ReadDirAll()
		require.NoError(t, err)
		aDir.mu.RLock()
		aRead := aDir.read
		aDir.mu.RUnlock()
		require.False(t, aRead.IsZero())

		root.ForgetPath("a/b/c", fs.EntryDirectory)

		bDir.mu.RLock()
		bRead := bDir.read
		bDir.mu.RUnlock()
		aDir.mu.RLock()
		aReadAfter := aDir.read
		aDir.mu.RUnlock()
		assert.True(t, bRead.IsZero(), "the cached parent is made stale")
		assert.Equal(t, aRead, aReadAfter, "the ancestor above the cached parent is left alone")
	})
}

// captureInfoLogs raises the log level to INFO, as fs.Infof logs nothing
// at the default level, and returns a function that gives the log lines
// written since. It restores the log level and output at the end of the
// test.
func captureInfoLogs(t *testing.T) (lines func() []string) {
	var mu sync.Mutex
	var captured []string
	ci := fs.GetConfig(context.Background())
	oldLevel := ci.LogLevel
	ci.LogLevel = fs.LogLevelInfo
	oldSlogLevel := log.Handler.SetLevel(slog.LevelInfo)
	log.Handler.SetOutput(func(level slog.Level, text string) {
		mu.Lock()
		captured = append(captured, text)
		mu.Unlock()
	})
	t.Cleanup(func() {
		log.Handler.ResetOutput()
		log.Handler.SetLevel(oldSlogLevel)
		ci.LogLevel = oldLevel
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(captured)
	}
}

// missLines returns the lines that report a directory cache miss.
func missLines(lines []string) (out []string) {
	for _, line := range lines {
		if strings.Contains(line, "dir cache miss") {
			out = append(out, line)
		}
	}
	return out
}

// ageDir moves the last read time of dir back by age.
func ageDir(dir *Dir, age time.Duration) {
	dir.mu.Lock()
	dir.read = dir.read.Add(-age)
	dir.mu.Unlock()
}

// expireDir makes the listing of dir older than --dir-cache-time.
func expireDir(dir *Dir) {
	ageDir(dir, time.Duration(dir.vfs.Opt.DirCacheTime)+time.Minute)
}

// newDirStatsVFS makes a VFS with --vfs-dir-cache-stats set (or not) and a
// warm listing of "dir", which holds "file1".
func newDirStatsVFS(t *testing.T, stats bool) (r *fstest.Run, v *VFS, dir *Dir) {
	opt := vfscommon.Opt
	opt.DirCacheStats = stats
	r, v = newTestVFSOpt(t, &opt)
	r.WriteObject(context.Background(), "dir/file1", "file1 contents", t1)
	node, err := v.Stat("dir")
	require.NoError(t, err)
	dir = node.(*Dir)
	_, err = dir.ReadDirAll()
	require.NoError(t, err)
	return r, v, dir
}

func requireDirCacheCounts(t *testing.T, v *VFS, keeps, misses uint64) {
	t.Helper()
	assert.Equal(t, keeps, v.dirKeeps.Load(), "keeps")
	assert.Equal(t, misses, v.dirMisses.Load(), "misses")
}

func TestDirCacheStatsOff(t *testing.T) {
	lines := captureInfoLogs(t)
	r, v, dir := newDirStatsVFS(t, false)
	r.WriteObject(context.Background(), "dir/new", "new", t1)
	expireDir(dir)

	assert.Contains(t, dirNames(t, dir), "new")

	_, found := v.Stats()["dirCache"]
	assert.False(t, found, "vfs/stats has no dirCache key")
	assert.Empty(t, missLines(lines()))
}

// gateListFs holds a List call after it has read the backend, so a
// forget can land while _readDir is unlocked.
type gateListFs struct {
	fs.Fs
	listed  chan struct{}
	release chan struct{}
	armed   bool
}

func (f *gateListFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	entries, err := f.Fs.List(ctx, dir)
	if f.armed && dir == "dir" {
		f.armed = false
		close(f.listed)
		<-f.release
	}
	return entries, err
}

func TestDirCacheStatsMissKeep(t *testing.T) {
	t.Run("Miss", func(t *testing.T) {
		lines := captureInfoLogs(t)
		r, v, dir := newDirStatsVFS(t, true)
		requireDirCacheCounts(t, v, 0, 0)
		r.WriteObject(context.Background(), "dir/new", "new", t1)
		expireDir(dir)

		assert.Contains(t, dirNames(t, dir), "new")

		requireDirCacheCounts(t, v, 0, 1)
		miss := missLines(lines())
		require.Len(t, miss, 1)
		assert.Contains(t, miss[0], "dir: dir cache miss: listing changed after")
	})

	t.Run("Keep", func(t *testing.T) {
		lines := captureInfoLogs(t)
		_, v, dir := newDirStatsVFS(t, true)
		expireDir(dir)

		assert.Equal(t, []string{"file1"}, dirNames(t, dir))

		requireDirCacheCounts(t, v, 1, 0)
		assert.Empty(t, missLines(lines()))
	})

	t.Run("Forget", func(t *testing.T) {
		r, v, dir := newDirStatsVFS(t, true)
		r.WriteObject(context.Background(), "dir/new", "new", t1)
		root, err := v.Root()
		require.NoError(t, err)

		root.ForgetPath("dir", fs.EntryDirectory)

		assert.Contains(t, dirNames(t, dir), "new")
		requireDirCacheCounts(t, v, 0, 0)
	})

	t.Run("Stats", func(t *testing.T) {
		r, v, dir := newDirStatsVFS(t, true)
		r.WriteObject(context.Background(), "dir/new", "new", t1)
		expireDir(dir)
		_ = dirNames(t, dir)
		expireDir(dir)
		_ = dirNames(t, dir)

		dirCache, ok := v.Stats()["dirCache"].(rc.Params)
		require.True(t, ok, "vfs/stats has a dirCache object")
		assert.Equal(t, rc.Params{"keeps": uint64(1), "misses": uint64(1)}, dirCache)
	})

	// A forget that lands while the re-list reads the backend leaves
	// neither a miss nor a keep.
	t.Run("ForgetDuringRelist", func(t *testing.T) {
		lines := captureInfoLogs(t)
		r := fstest.NewRun(t)
		ctx := context.Background()
		r.WriteObject(ctx, "dir/old", "old", t1)
		w := &gateListFs{Fs: r.Fremote, listed: make(chan struct{}), release: make(chan struct{})}
		root := cNewRoot(t, w, func(ctx context.Context, ci *fs.ConfigInfo, opt *vfscommon.Options) context.Context {
			opt.DirCacheStats = true
			return ctx
		})
		node, err := root.Stat("dir")
		require.NoError(t, err)
		dir := node.(*Dir)
		_ = dirNames(t, dir)
		expireDir(dir)

		w.armed = true
		done := make(chan error, 1)
		go func() { _, err := dir.ReadDirAll(); done <- err }()
		<-w.listed
		r.WriteObject(ctx, "dir/new", "new", t1)
		root.ForgetPath("dir", fs.EntryDirectory)
		close(w.release)
		require.NoError(t, <-done)

		requireDirCacheCounts(t, root.vfs, 0, 0)
		assert.Empty(t, missLines(lines()))
	})
}

func TestDirCacheStatsAfterCleanup(t *testing.T) {
	// cleanup ages dir by age, then runs the cleanup timer's function
	cleanup := func(dir *Dir, age time.Duration) {
		ageDir(dir, age)
		dir.cacheCleanup()
	}
	ttlAge := func(dir *Dir) time.Duration { return time.Duration(dir.vfs.Opt.DirCacheTime) + time.Minute }

	t.Run("Miss", func(t *testing.T) {
		lines := captureInfoLogs(t)
		r, v, dir := newDirStatsVFS(t, true)
		cleanup(dir, ttlAge(dir))
		r.WriteObject(context.Background(), "dir/new", "new", t1)

		assert.Contains(t, dirNames(t, dir), "new")

		requireDirCacheCounts(t, v, 0, 1)
		miss := missLines(lines())
		require.Len(t, miss, 1)
		assert.Contains(t, miss[0], "dir: dir cache miss: listing changed after")
	})

	t.Run("Keep", func(t *testing.T) {
		_, v, dir := newDirStatsVFS(t, true)
		cleanup(dir, ttlAge(dir))

		assert.Equal(t, []string{"file1"}, dirNames(t, dir))

		requireDirCacheCounts(t, v, 1, 0)
	})

	t.Run("Forget", func(t *testing.T) {
		r, v, dir := newDirStatsVFS(t, true)
		cleanup(dir, ttlAge(dir))
		r.WriteObject(context.Background(), "dir/new", "new", t1)
		root, err := v.Root()
		require.NoError(t, err)

		root.ForgetPath("dir", fs.EntryDirectory)

		assert.Contains(t, dirNames(t, dir), "new")
		requireDirCacheCounts(t, v, 0, 0)
	})

	t.Run("OlderThanWindow", func(t *testing.T) {
		r, v, dir := newDirStatsVFS(t, true)
		cleanup(dir, dirCacheStatsWindow+time.Minute)
		r.WriteObject(context.Background(), "dir/new", "new", t1)

		assert.Contains(t, dirNames(t, dir), "new")

		requireDirCacheCounts(t, v, 0, 0)
	})

	// The first cleanup sweeps, so a record that ages past the window
	// afterwards is still there and only the window check ignores it.
	t.Run("RecordOlderThanWindow", func(t *testing.T) {
		r, v, dir := newDirStatsVFS(t, true)
		cleanup(dir, ttlAge(dir))
		v.dirStatsMu.Lock()
		record, found := v.dirStatsRecords["dir"]
		require.True(t, found, "the cleanup left a record")
		record.read = record.read.Add(-dirCacheStatsWindow)
		v.dirStatsRecords["dir"] = record
		v.dirStatsMu.Unlock()
		r.WriteObject(context.Background(), "dir/new", "new", t1)

		assert.Contains(t, dirNames(t, dir), "new")

		requireDirCacheCounts(t, v, 0, 0)
	})

	// A listing already older than the window is not recorded, even when the
	// sweep that would drop it has run recently.
	t.Run("NotRecordedOlderThanWindow", func(t *testing.T) {
		_, v, dir := newDirStatsVFS(t, true)
		v.dirStatsMu.Lock()
		v.dirStatsSwept = time.Now()
		v.dirStatsMu.Unlock()

		cleanup(dir, dirCacheStatsWindow+time.Minute)

		v.dirStatsMu.Lock()
		defer v.dirStatsMu.Unlock()
		assert.Empty(t, v.dirStatsRecords)
	})

	// The sweep drops the records older than the window and keeps the rest.
	t.Run("Sweep", func(t *testing.T) {
		_, v, dir := newDirStatsVFS(t, true)
		now := time.Now()
		v.dirStatsMu.Lock()
		v.dirStatsRecords = map[string]dirStatsRecord{
			"old":    {read: now.Add(-dirCacheStatsWindow - time.Minute)},
			"recent": {read: now},
		}
		v.dirStatsMu.Unlock()

		cleanup(dir, ttlAge(dir))

		v.dirStatsMu.Lock()
		defer v.dirStatsMu.Unlock()
		assert.NotContains(t, v.dirStatsRecords, "old")
		assert.Contains(t, v.dirStatsRecords, "recent")
		assert.Contains(t, v.dirStatsRecords, "dir")
	})

	t.Run("Children", func(t *testing.T) {
		r, v, dir := newDirStatsVFS(t, true)
		r.WriteObject(context.Background(), "dir/sub/file2", "file2 contents", t1)
		root, err := v.Root()
		require.NoError(t, err)
		// A forget makes the next listing of dir see sub, and counts nothing
		root.ForgetPath("dir", fs.EntryDirectory)
		_ = dirNames(t, dir)
		node, err := dir.Stat("sub")
		require.NoError(t, err)
		sub := node.(*Dir)
		_ = dirNames(t, sub)
		requireDirCacheCounts(t, v, 0, 0)

		// Only dir is stale, but the cleanup drops sub with it
		cleanup(dir, ttlAge(dir))
		assert.Equal(t, []string{"file1", "sub"}, dirNames(t, dir))
		node, err = dir.Stat("sub")
		require.NoError(t, err)
		assert.Equal(t, []string{"file2"}, dirNames(t, node.(*Dir)))

		requireDirCacheCounts(t, v, 2, 0)
	})

	t.Run("Off", func(t *testing.T) {
		lines := captureInfoLogs(t)
		r, v, dir := newDirStatsVFS(t, false)
		cleanup(dir, ttlAge(dir))
		r.WriteObject(context.Background(), "dir/new", "new", t1)

		assert.Contains(t, dirNames(t, dir), "new")

		requireDirCacheCounts(t, v, 0, 0)
		assert.Empty(t, missLines(lines()))
		assert.Nil(t, v.dirStatsRecords)
	})
}

// A file replaced by a directory of the same name changes the listing sum.
func TestListingSumEntryType(t *testing.T) {
	asFile := listingSum(map[string]Node{"name": &File{}})
	asDir := listingSum(map[string]Node{"name": &Dir{}})
	assert.NotEqual(t, asFile, asDir)
}
