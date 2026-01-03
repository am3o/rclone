package api

import (
	"context"
	"fmt"
	"io"
	"time"

	protonDriveAPI "github.com/henrybear327/Proton-API-Bridge"
	"github.com/henrybear327/go-proton-api"
	"github.com/pquerna/otp/totp"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
)

type Provider struct {
	//TODO: initialize the pacer to call them
	pacer  *fs.Pacer
	m      configmap.Mapper
	client *protonDriveAPI.ProtonDrive
}

// shouldRetry returns a boolean as to whether this err deserves to be
// retried.  It returns the err as a convenience
func shouldRetry(_ context.Context, err error) (bool, error) {
	return false, err
}

func NewProvider(ctx context.Context, opt *Options, m configmap.Mapper, pacer *fs.Pacer) (Provider, error) {
	config := protonDriveAPI.NewDefaultConfig()
	config.AppVersion = opt.AppVersion
	config.UserAgent = opt.UserAgent

	config.ReplaceExistingDraft = opt.ReplaceExistingDraft
	config.EnableCaching = opt.EnableCaching

	// let's see if we have the cached access credential
	uid, accessToken, refreshToken, saltedKeyPass, isActive := getConfigMap(m)
	if isActive {
		config.UseReusableLogin = true

		config.ReusableCredential.UID = uid
		config.ReusableCredential.AccessToken = accessToken
		config.ReusableCredential.RefreshToken = refreshToken
		config.ReusableCredential.SaltedKeyPass = saltedKeyPass

		/* credential will be nil since access credentials are passed in */
		client, _, err := protonDriveAPI.NewProtonDrive(ctx, config, authHandler(m), deAuthHandler(m))
		if err != nil {
			// clear the access token on failure
			clearConfigMap(m)

			return Provider{}, fmt.Errorf("couldn't initialize a new proton drive instance: %w", err)
		}

		return Provider{
			client: client,
			pacer:  pacer,
		}, nil
	}

	// if not, let's try to log the user in using username and password (and 2FA if required)
	config.UseReusableLogin = false
	config.FirstLoginCredential.Username = opt.Username
	config.FirstLoginCredential.Password = opt.Password
	config.FirstLoginCredential.MailboxPassword = opt.MailboxPassword
	// if 2FA code is provided, use it; otherwise, generate one using the OTP secret key if provided
	config.FirstLoginCredential.TwoFA = opt.TwoFA
	if opt.TwoFA == "" && opt.OtpSecretKey != "" {
		code, err := totp.GenerateCode(opt.OtpSecretKey, time.Now())
		if err != nil {
			return Provider{}, fmt.Errorf("couldn't generate 2FA code: %w", err)
		}

		config.FirstLoginCredential.TwoFA = code
	}

	client, auth, err := protonDriveAPI.NewProtonDrive(ctx, config, authHandler(m), deAuthHandler(m))
	if err != nil {
		return Provider{}, fmt.Errorf("couldn't initialize a new proton drive instance: %w", err)
	}

	setConfigMap(m, auth.UID, auth.AccessToken, auth.RefreshToken, auth.SaltedKeyPass)
	return Provider{
		client: client,
	}, nil
}

func (p *Provider) RootLinkId() string {
	return p.client.MainShare.LinkID
}

func (p *Provider) SearchByNameInActiveFolderByID(ctx context.Context, folderLinkId, leaf string, onlyFolder, onlyFiles bool) (*proton.Link, error) {
	var link *proton.Link
	if err := p.pacer.Call(func() (bool, error) {
		var err error
		link, err = p.client.SearchByNameInActiveFolderByID(ctx, folderLinkId, leaf, onlyFolder, onlyFiles, proton.LinkStateActive)
		return false, err
	}); err != nil {
		return nil, err
	}

	return link, nil
}

// CleanUp deletes all files currently in trash
func (p *Provider) CleanUp(ctx context.Context) error {
	return p.pacer.Call(func() (bool, error) {
		err := p.client.EmptyTrash(ctx)
		return false, err
	})
}

func (p *Provider) ClearCache() {
	p.client.ClearCache()
}

func (p *Provider) Usage(ctx context.Context) (int64, int64, error) {
	var user *proton.User
	if err := p.pacer.Call(func() (bool, error) {
		var err error
		user, err = p.client.About(ctx)
		return shouldRetry(ctx, err)
	}); err != nil {
		return 0, 0, err
	}

	return user.UsedSpace, user.MaxSpace, nil
}

func (p *Provider) ActiveRevisionAttrs(ctx context.Context, id string) (*protonDriveAPI.FileSystemAttrs, error) {
	var attrs *protonDriveAPI.FileSystemAttrs
	if err := p.pacer.Call(func() (bool, error) {
		var err error
		attrs, err = p.client.GetActiveRevisionAttrsByID(ctx, id)
		return false, err
	}); err != nil {
		return nil, err
	}

	return attrs, nil
}

// readMetaDataForLink reads the metadata from the remote
func (p *Provider) ReadMetaDataForLink(ctx context.Context, link *proton.Link) (*protonDriveAPI.FileSystemAttrs, error) {
	var fileSystemAttrs *protonDriveAPI.FileSystemAttrs

	if err := p.pacer.Call(func() (bool, error) {
		var err error
		fileSystemAttrs, err = p.client.GetActiveRevisionAttrs(ctx, link)
		return false, err
	}); err != nil {
		return nil, err
	}

	// TODO: only return this values
	// if fileSystemAttrs != nil {
	// 	obj.modTime = fileSystemAttrs.ModificationTime
	// 	obj.originalSize = &fileSystemAttrs.Size
	// 	obj.blockSizes = fileSystemAttrs.BlockSizes
	// 	obj.digests = &fileSystemAttrs.Digests
	// }

	return fileSystemAttrs, nil
}

func (p *Provider) MoveFile(ctx context.Context, src, dst, leaf string) error {
	if err := p.pacer.Call(func() (bool, error) {
		return false, p.client.MoveFileByID(ctx, src, dst, leaf)
	}); err != nil {
		return err
	}

	return nil
}

func (p *Provider) ListDirectory(ctx context.Context, folderLinkId string) ([]*protonDriveAPI.ProtonDirectoryData, error) {
	// TODO: Change to different data structure
	var foldersAndFiles []*protonDriveAPI.ProtonDirectoryData
	if err := p.pacer.Call(func() (bool, error) {
		var err error
		foldersAndFiles, err = p.client.ListDirectory(ctx, folderLinkId)
		return false, err
	}); err != nil {
		return nil, err
	}

	return foldersAndFiles, nil
}

func (p *Provider) CreateDirectory(ctx context.Context, parent string, leaf string) (string, error) {
	var result string
	if err := p.pacer.Call(func() (bool, error) {
		var err error
		result, err = p.client.CreateNewFolderByID(ctx, parent, leaf)
		return shouldRetry(ctx, err)
	}); err != nil {
		return "", err
	}

	return result, nil
}

func (p *Provider) RemoveDirectory(ctx context.Context, directoryId string, onlyEmpty bool) error {
	// TODO: add some more context to the error?
	return p.pacer.Call(func() (bool, error) {
		return false, p.client.MoveFolderToTrashByID(ctx, directoryId, true)
	})
}

func (p *Provider) DownloadFile(ctx context.Context, id string, offset int64) (io.ReadCloser, *protonDriveAPI.FileSystemAttrs, int64, error) {
	var reader io.ReadCloser
	var fileSystemAttrs *protonDriveAPI.FileSystemAttrs
	var size int64
	var err error
	if err = p.pacer.Call(func() (bool, error) {
		reader, size, fileSystemAttrs, err = p.client.DownloadFileByID(ctx, id, offset)
		return false, err
	}); err != nil {
		return nil, nil, 0, err
	}

	return reader, fileSystemAttrs, size, nil
}

func (p *Provider) UploadFile(ctx context.Context, parent, name string, modTime time.Time, in io.Reader) (string, *proton.RevisionXAttrCommon, error) {
	var id string
	var attrs *proton.RevisionXAttrCommon
	if err := p.pacer.Call(func() (bool, error) {
		var err error
		id, attrs, err = p.client.UploadFileByReader(ctx, parent, name, modTime, in, 0)
		return false, err
	}); err != nil {
		return "", nil, err
	}
	return id, attrs, nil
}

func (p *Provider) RemoveFile(ctx context.Context, id string) error {
	return p.pacer.Call(func() (bool, error) {
		return false, p.client.MoveFileToTrashByID(ctx, id)
	})
}

func (p *Provider) Logout(ctx context.Context) error {
	return p.pacer.Call(func() (bool, error) {
		return false, p.client.Logout(ctx)
	})
}
