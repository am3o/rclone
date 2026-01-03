package protondrive

import (
	"context"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/henrybear327/go-proton-api"
	"github.com/rclone/rclone/backend/protondrive/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/pacer"
)

// Fs represents a remote proton drive
type Fs struct {
	// Notice that for ProtonDrive, it's attached under rootLink (usually /root)
	root     string             // the path we are working on.
	name     string             // name of this remote
	opt      api.Options        // parsed config options
	ci       *fs.ConfigInfo     // global config
	features *fs.Features       // optional features
	pacer    *fs.Pacer          // pacer for API calls
	dirCache *dircache.DirCache // Map of directory path to directory id

	provider api.Provider // the Proton API bridging
}

// NewFs constructs an Fs from the path, container:path
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	// Parse config into Options struct
	var opts api.Options
	if err := configstruct.Set(m, &opts); err != nil {
		return nil, err
	}

	if opts.Password != "" {
		var err error
		opts.Password, err = obscure.Reveal(opts.Password)
		if err != nil {
			return nil, fmt.Errorf("couldn't decrypt password: %w", err)
		}
	}

	if opts.MailboxPassword != "" {
		var err error
		opts.MailboxPassword, err = obscure.Reveal(opts.MailboxPassword)
		if err != nil {
			return nil, fmt.Errorf("couldn't decrypt mailbox password: %w", err)
		}
	}

	if opts.OtpSecretKey != "" {
		var err error
		opts.OtpSecretKey, err = obscure.Reveal(opts.OtpSecretKey)
		if err != nil {
			return nil, fmt.Errorf("couldn't decrypt OtpSecretKey: %w", err)
		}
	}

	provider, err := api.NewProvider(ctx, &opts, m, fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(minSleep), pacer.MaxSleep(maxSleep), pacer.DecayConstant(decayConstant))))
	if err != nil {
		return nil, err
	}

	f := Fs{
		name:     name,
		root:     strings.Trim(root, "/"),
		opt:      opts,
		ci:       fs.GetConfig(ctx),
		provider: provider,
	}

	f.features = (&fs.Features{
		ReadMimeType:            true,
		CanHaveEmptyDirectories: true,
		/* can't have multiple threads downloading
		The raw file is split into equally-sized (currently 4MB, but it might change in the future, say to 8MB, 16MB, etc.) blocks, except the last one which might be smaller than 4MB.
		Each block is encrypted separately, where the size and sha1 after the encryption is performed on the block is added to the metadata of the block, but the original block size and sha1 is not in the metadata.
		We can make assumption and implement the chunker, but for now, we would rather be safe about it, and let the block being concurrently downloaded and decrypted in the background, to speed up the download operation!
		*/
		NoMultiThreading: true,
	}).Fill(ctx, &f)

	root = f.sanitizePath(root)
	f.dirCache = dircache.New(
		root, /* root folder path */
		//FIXME: change this linkID
		//FIXME: investigate into the mainshare-linkid -> empty LinkID error
		provider.RootLinkId(),
		&f,
	)

	if err := f.dirCache.FindRoot(ctx, false); err != nil {
		// if the root directory is not found, the initialization will still work
		// but if it's other kinds of error, then we raise it
		if err != fs.ErrorDirNotFound {
			return nil, fmt.Errorf("couldn't initialize a new root remote: %w", err)
		}

		// Assume it is a file (taken and modified from box.go)
		root, remote := dircache.SplitPath(root)
		tempF := f
		tempF.dirCache = dircache.New(root, provider.RootLinkId(), &tempF)
		tempF.root = root

		// Make new Fs which is the parent
		if err := tempF.dirCache.FindRoot(ctx, false); err != nil {
			// No root so return old f
			return &f, nil
		}

		if _, err := tempF.newObject(ctx, remote); err != nil {
			switch err {
			case fs.ErrorObjectNotFound:
				// File doesn't exist so return old f
				return &f, nil
			default:
				return nil, err
			}
		}

		f.features.Fill(ctx, &tempF)

		// XXX: update the old f here instead of returning tempF, since
		// `features` were already filled with functions having *f as a receiver.
		// See https://github.com/rclone/rclone/issues/2182
		f.dirCache = tempF.dirCache
		f.root = tempF.root

		// return an error with an fs which points to the parent
		return &f, fs.ErrorIsFile
	}

	return &f, nil
}

// Name of the remote (as passed into NewFs)
func (f *Fs) Name() string {
	return f.name
}

// Root of the remote (as passed into NewFs)
func (f *Fs) Root() string {
	return f.opt.Enc.ToStandardPath(f.root)
}

// String converts this Fs to a string
func (f *Fs) String() string {
	return fmt.Sprintf("proton drive root link ID '%s'", f.root)
}

// Features returns the optional features of this Fs
func (f *Fs) Features() *fs.Features {
	return f.features
}

// run all the dir/remote through this
func (f *Fs) sanitizePath(value string) string {
	// FIXME: refactor this function
	value = path.Clean(value)
	if value == "." || value == "/" {
		return ""
	}

	return f.opt.Enc.FromStandardPath(value)
}

// CleanUp deletes all files currently in trash
func (f *Fs) CleanUp(ctx context.Context) error {
	return f.provider.CleanUp(ctx)
}

// NewObject finds the Object at remote.  If it can't be found
// it returns the error ErrorObjectNotFound.
//
// If remote points to a directory then it should return
// ErrorIsDir if possible without doing any extra work,
// otherwise ErrorObjectNotFound.
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	link, err := f.getObjectLink(ctx, remote)
	if err != nil {
		return nil, err
	}
	return f.newObjectWithLink(ctx, remote, link)
}

// TODO: investigate if necessary
func (f *Fs) getObjectLink(ctx context.Context, remote string) (*proton.Link, error) {
	// attempt to locate the file
	leaf, folderLinkID, err := f.dirCache.FindPath(ctx, f.sanitizePath(remote), false)
	if err != nil {
		if err == fs.ErrorDirNotFound {
			// parent folder of the file not found, we for sure can't find the file
			return nil, fs.ErrorObjectNotFound
		}
		// other error has occurred
		return nil, err
	}

	link, err := f.provider.SearchByNameInActiveFolderByID(ctx, folderLinkID, leaf, true, false)
	switch {
	case err != nil:
		return nil, err
	case link == nil:
		return nil, fs.ErrorObjectNotFound
	default:
		return link, nil
	}
}

// Return an Object from a path and link
//
// If it can't be found it returns the error fs.ErrorObjectNotFound.
func (f *Fs) newObjectWithLink(ctx context.Context, remote string, link *proton.Link) (fs.Object, error) {
	// TODO: maybe not needed for the dependency of proton.link
	obj := Object{
		id:          link.LinkID,
		size:        link.Size,
		fs:          f,
		remote:      remote,
		modTime:     time.Unix(link.ModifyTime, 0),
		createdTime: time.Unix(link.CreateTime, 0),
		mimetype:    link.MIMEType,
		link:        link,
	}

	// FIXME: check it out, again - abstraction between proton and layers of fs
	fileSystemAttrs, err := obj.fs.provider.ReadMetaDataForLink(ctx, link)
	if err != nil {
		return nil, err
	}

	if fileSystemAttrs != nil {
		obj.modTime = fileSystemAttrs.ModificationTime
		obj.originalSize = &fileSystemAttrs.Size
		obj.blockSizes = fileSystemAttrs.BlockSizes
		obj.digests = &fileSystemAttrs.Digests
	}

	return &obj, nil
}

// Return an Object from a path only
//
// If it can't be found it returns the error fs.ErrorObjectNotFound.
func (f *Fs) newObject(ctx context.Context, remote string) (fs.Object, error) {
	link, err := f.getObjectLink(ctx, remote)
	if err != nil {
		return nil, err
	}
	return f.newObjectWithLink(ctx, remote, link)
}

// List the objects and directories in dir into entries.  The
// entries can be returned in any order but should be for a
// complete directory.
//
// dir should be "" to list the root, and should not have
// trailing slashes.
//
// This should return ErrDirNotFound if the directory isn't
// found.
// Notice that this function is expensive since everything on proton is encrypted
// So having a remote with 10k files, during operations like sync, might take a while and lots of bandwidth!
func (f *Fs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	folderLinkID, err := f.dirCache.FindDir(ctx, f.sanitizePath(dir), false) // will handle ErrDirNotFound here
	if err != nil {
		return nil, err
	}

	foldersAndFiles, err := f.provider.ListDirectory(ctx, folderLinkID)
	if err != nil {
		return nil, err
	}

	entries := make(fs.DirEntries, 0)
	for _, entry := range foldersAndFiles {
		remote := path.Join(dir, f.opt.Enc.ToStandardName(entry.Name))

		if entry.IsFolder {
			f.dirCache.Put(remote, entry.Link.LinkID)
			dir := fs.NewDir(remote, time.Unix(entry.Link.ModifyTime, 0)).SetID(entry.Link.LinkID)
			entries = append(entries, dir)
		} else {
			obj, err := f.newObjectWithLink(ctx, remote, entry.Link)
			if err != nil {
				return nil, err
			}
			entries = append(entries, obj)
		}
	}

	return entries, nil
}

// FindLeaf finds a directory of name leaf in the folder with ID pathID
//
// This should be implemented by the backend and will be called by the
// dircache package when appropriate.
func (f *Fs) FindLeaf(ctx context.Context, pathID, leaf string) (string, bool, error) {
	/* f.opt.Enc.FromStandardName(leaf) not required since the DirCache only process sanitized path */

	//TODO: check the object Link
	link, err := f.provider.SearchByNameInActiveFolderByID(ctx, pathID, leaf, false, true)
	switch {
	case err != nil:
		return "", false, err
	case link == nil:
		return "", false, nil
	default:
		return link.LinkID, true, nil
	}
}

// CreateDir makes a directory with pathID as parent and name leaf
//
// This should be implemented by the backend and will be called by the
// dircache package when appropriate.
func (f *Fs) CreateDir(ctx context.Context, pathID, leaf string) (string, error) {
	/* f.opt.Enc.FromStandardName(leaf) not required since the DirCache only process sanitized path */

	folder, err := f.provider.CreateDirectory(ctx, pathID, leaf)
	if err != nil {
		return "", err
	}

	return folder, err
}

// Put in to the remote path with the modTime given of the given size
//
// When called from outside an Fs by rclone, src.Size() will always be >= 0.
// But for unknown-sized objects (indicated by src.Size() == -1), Put should either
// return an error or upload it properly (rather than e.g. calling panic).
//
// May create the object even if it returns an error - if so
// will return the object and the error, otherwise will return
// nil and the error
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	size := src.Size()
	if size < 0 {
		return nil, errCanNotUploadFileWithUnknownSize
	}

	existingObj, err := f.NewObject(ctx, src.Remote())
	switch err {
	case nil:
		// object is found, we add an revision to it
		return existingObj, existingObj.Update(ctx, in, src, options...)
	case fs.ErrorObjectNotFound:
		// object not found, so we need to create it
		remote := src.Remote()
		size := src.Size()
		modTime := src.ModTime(ctx)

		obj, err := f.createObject(ctx, remote, modTime, size)
		if err != nil {
			return nil, err
		}
		return obj, obj.Update(ctx, in, src, options...)
	default:
		// real error caught
		return nil, err
	}
}

// Creates from the parameters passed in a half finished Object which
// must have setMetaData called on it
//
// Returns the object, leaf, directoryID and error.
//
// Used to create new objects
func (f *Fs) createObject(ctx context.Context, remote string, modTime time.Time, size int64) (*Object, error) {
	//                 ˇ-------ˇ filename
	// e.g. /root/a/b/c/test.txt
	//      ^~~~~~~~~~~^ dirPath

	// Create the directory for the object if it doesn't exist
	_, _, err := f.dirCache.FindPath(ctx, f.sanitizePath(remote), true)
	if err != nil {
		return nil, err
	}

	// Temporary Object under construction
	return &Object{
		fs:           f,
		remote:       remote,
		size:         size,
		originalSize: nil,
		id:           "",
		modTime:      modTime,
		mimetype:     "",
		link:         nil,
	}, nil
}

// Mkdir makes the directory (container, bucket)
//
// Shouldn't return an error if it already exists
func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	_, err := f.dirCache.FindDir(ctx, f.sanitizePath(dir), true)
	return err
}

// Rmdir removes the directory (container, bucket) if empty
//
// Return an error if it doesn't exist or isn't empty
func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	folderLinkID, err := f.dirCache.FindDir(ctx, f.sanitizePath(dir), false)
	if err == fs.ErrorDirNotFound {
		return fmt.Errorf("[Rmdir] cannot find LinkID for dir %s (%s)", dir, f.sanitizePath(dir))
	} else if err != nil {
		return err
	}

	// FIXME: do we need the save-mode?
	if err := f.provider.RemoveDirectory(ctx, folderLinkID, true); err != nil {
		return err
	}

	f.dirCache.FlushDir(f.sanitizePath(dir))
	return nil
}

// Precision of the ModTimes in this Fs
func (f *Fs) Precision() time.Duration {
	return time.Second
}

// DirCacheFlush an optional interface to flush internal directory cache
// DirCacheFlush resets the directory cache - used in testing
// as an optional interface
func (f *Fs) DirCacheFlush() {
	f.dirCache.ResetRoot()
	f.provider.ClearCache()
}

// Hashes returns the supported hash types of the filesystem
func (f *Fs) Hashes() hash.Set {
	return hash.Set(hash.SHA1)
}

// About gets quota information
func (f *Fs) About(ctx context.Context) (*fs.Usage, error) {
	used, total, err := f.provider.Usage(ctx)
	if err != nil {
		return nil, err
	}

	free := total - used
	return &fs.Usage{
		Total: &total,
		Used:  &used,
		Free:  &free,
	}, nil
}

// Purge all files in the directory specified
//
// Implement this if you have a way of deleting all the files
// quicker than just running Remove() on the result of List()
//
// Return an error if it doesn't exist
func (f *Fs) Purge(ctx context.Context, dir string) error {
	root := path.Join(f.root, dir)
	if root == "" {
		// we can't remove the root directory, but we can list the directory and delete every folder and file in here
		return errCanNotPurgeRootDirectory
	}

	folderLinkID, err := f.dirCache.FindDir(ctx, f.sanitizePath(dir), false)
	if err != nil {
		return err
	}

	if err := f.provider.RemoveDirectory(ctx, folderLinkID, false); err != nil {
		return err
	}

	f.dirCache.FlushDir(dir)
	return nil
}

// Disconnect the current user
func (f *Fs) Disconnect(ctx context.Context) error {
	return f.provider.Logout(ctx)
}

// Move src to this remote using server-side move operations.
// This is stored with the remote path given.
// It returns the destination Object and a possible error.
// Will only be called if src.Fs().Name() == f.Name()
// If it isn't possible then return fs.ErrorCantMove
func (f *Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	srcObj, ok := src.(*Object)
	if !ok {
		fs.Debugf(src, "Can't move - not same remote type")
		return nil, fs.ErrorCantMove
	}

	// check if the remote (dst) exists
	if _, err := f.NewObject(ctx, remote); err != nil {
		if err != fs.ErrorObjectNotFound {
			return nil, err
		}
		// object is indeed not found
	} else {
		// object at the dst exists
		return nil, fs.ErrorCantMove
	}

	// attempt the move
	dstLeaf, dstDirectoryID, err := f.dirCache.FindPath(ctx, f.sanitizePath(remote), true)
	if err != nil {
		return nil, err
	}

	if err := f.provider.MoveFile(ctx, srcObj.id, dstDirectoryID, dstLeaf); err != nil {
		return nil, err
	}

	f.dirCache.FlushDir(f.sanitizePath(src.Remote()))

	return f.NewObject(ctx, remote)
}

// DirMove moves src, srcRemote to this remote at dstRemote
// using server-side move operations.
//
// Will only be called if src.Fs().Name() == f.Name()
//
// If it isn't possible then return fs.ErrorCantDirMove
//
// If destination exists then return fs.ErrorDirExists
func (f *Fs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	srcFs, ok := src.(*Fs)
	if !ok {
		fs.Debugf(srcFs, "Can't move directory - not same remote type")
		return fs.ErrorCantDirMove
	}

	srcID, _, _, dstDirectoryID, dstLeaf, err := f.dirCache.DirMove(ctx, srcFs.dirCache, f.sanitizePath(srcFs.root), f.sanitizePath(srcRemote), f.sanitizePath(f.root), f.sanitizePath(dstRemote))
	if err != nil {
		return err
	}

	if err := f.provider.MoveFile(ctx, srcID, dstDirectoryID, dstLeaf); err != nil {
		return err
	}

	srcFs.dirCache.FlushDir(f.sanitizePath(srcRemote))

	return nil
}
