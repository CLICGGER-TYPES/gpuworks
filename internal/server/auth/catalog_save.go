package auth

import (
	"crypto/hmac"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// This receipt is scoped to a single deployment snapshot and its exact
// export. It grants no login or catalog permissions. The fixed purpose is
// outside the JWT signing format.
func (s *TokenSigner) CatalogSaveToken(account uint, snapshot, digest string) string {
	expires := strconv.FormatInt(time.Now().Add(5*time.Minute).Unix(), 10)
	return expires + "." + s.catalogMAC(account, snapshot, digest, expires)
}

func (s *TokenSigner) catalogMAC(account uint, snapshot, digest, expires string) string {
	return s.mac(fmt.Sprintf("catalog-save/v1\n%d\n%s\n%s\n%s", account, snapshot, digest, expires))
}

func (s *TokenSigner) ValidCatalogSave(token string, account uint, snapshot, digest string) bool {
	expires, tag, ok := strings.Cut(token, ".")
	end, err := strconv.ParseInt(expires, 10, 64)
	return ok && err == nil && end > time.Now().Unix() && account != 0 && s != nil && hmac.Equal([]byte(tag), []byte(s.catalogMAC(account, snapshot, digest, expires)))
}
