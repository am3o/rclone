package api

import "github.com/rclone/rclone/lib/encoder"

// Options defines the configuration for this backend
type Options struct {
	MailboxPassword string `config:"mailbox_password"`
	OtpSecretKey    string `config:"otp_secret_key"`
	Password        string `config:"password"`
	TwoFA           string `config:"2fa"`
	Username        string `config:"username"`

	// advanced
	AppVersion           string               `config:"app_version"`
	EnableCaching        bool                 `config:"enable_caching"`
	Enc                  encoder.MultiEncoder `config:"encoding"`
	ReplaceExistingDraft bool                 `config:"replace_existing_draft"`
	ReportOriginalSize   bool                 `config:"original_file_size"`
	UserAgent            string               `config:"user_agent"`
}
