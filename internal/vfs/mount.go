package vfs

import (
	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// noFlush keeps the kernel from sending FLUSH. The player API holds files of our own mount: a
// forked child closes its copies of them before exec, the fork waits for that close, and a
// stop-the-world waits for the fork, so nobody is left to answer. Nothing here uses FLUSH; the
// last close still arrives as RELEASE.
type noFlush struct{ fuse.RawFileSystem }

func (n noFlush) Open(cancel <-chan struct{}, in *fuse.OpenIn, out *fuse.OpenOut) fuse.Status {
	s := n.RawFileSystem.Open(cancel, in, out)
	out.OpenFlags |= fuse.FOPEN_NOFLUSH // Linux 5.16+
	return s
}

func (n noFlush) Create(cancel <-chan struct{}, in *fuse.CreateIn, name string, out *fuse.CreateOut) fuse.Status {
	s := n.RawFileSystem.Create(cancel, in, name, out)
	out.OpenFlags |= fuse.FOPEN_NOFLUSH
	return s
}

// Flush answers older kernels, which stop asking after the first ENOSYS.
func (noFlush) Flush(<-chan struct{}, *fuse.FlushIn) fuse.Status { return fuse.ENOSYS }

// Mount is fs.Mount for a tree this process also reads through its own mount.
func Mount(dir string, root fs.InodeEmbedder, opts *fs.Options) (*fuse.Server, error) {
	srv, err := fuse.NewServer(noFlush{fs.NewNodeFS(root, opts)}, dir, &opts.MountOptions)
	if err != nil {
		return nil, err
	}
	go srv.Serve()
	if err := srv.WaitMount(); err != nil {
		return nil, err
	}
	return srv, nil
}
