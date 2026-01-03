package api

import (
	"github.com/henrybear327/go-proton-api"
	"github.com/rclone/rclone/fs/config/configmap"
)

const (
	clientUIDKey           = "client_uid"
	clientAccessTokenKey   = "client_access_token"
	clientRefreshTokenKey  = "client_refresh_token"
	clientSaltedKeyPassKey = "client_salted_key_pass"
)

func getConfigMap(m configmap.Mapper) (uid, accessToken, refreshToken, saltedKeyPass string, ok bool) {
	if accessToken, ok = m.Get(clientAccessTokenKey); !ok {
		return
	}

	if uid, ok = m.Get(clientUIDKey); !ok {
		return
	}

	if refreshToken, ok = m.Get(clientRefreshTokenKey); !ok {
		return
	}

	if saltedKeyPass, ok = m.Get(clientSaltedKeyPassKey); !ok {
		return
	}

	// empty strings are considered "ok" by m.Get, which is not true business-wise
	ok = accessToken != "" && uid != "" && refreshToken != "" && saltedKeyPass != ""

	return
}

func setConfigMap(m configmap.Mapper, uid, accessToken, refreshToken, saltedKeyPass string) {
	m.Set(clientUIDKey, uid)
	m.Set(clientAccessTokenKey, accessToken)
	m.Set(clientRefreshTokenKey, refreshToken)
	m.Set(clientSaltedKeyPassKey, saltedKeyPass)
}

func clearConfigMap(m configmap.Mapper) {
	setConfigMap(m, "", "", "", "")
}

func authHandler(m configmap.Mapper) func(auth proton.Auth) {
	return func(auth proton.Auth) {
		//FIXME: be careful with the saltedkey password - empty
		setConfigMap(m, auth.UID, auth.AccessToken, auth.RefreshToken, "")
	}
}

func deAuthHandler(m configmap.Mapper) func() {
	return func() {
		clearConfigMap(m)
	}
}
