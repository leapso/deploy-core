// Package ids generates the opaque prefixed ids of the API (prj_…, svc_…).
// They are ULIDs: sortable by time, they also serve as cursors.
package ids

import (
	"crypto/rand"
	"encoding/hex"
	"regexp"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
)

const (
	Project    = "prj"
	Service    = "svc"
	Deployment = "dep"
	Job        = "job"
	APIKey     = "key"
	Plan       = "bkp"
	Run        = "bkr"
	Instance   = "srv"
)

// New returns a new id, e.g. "svc_01JH0Z7R2T5W8Y1P4Q6S9U3V5X".
func New(prefix string) string {
	return prefix + "_" + ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader).String()
}

// Short returns the last 6 characters (random part) in lowercase.
func Short(id string) string {
	if len(id) < 6 {
		return strings.ToLower(id)
	}
	return strings.ToLower(id[len(id)-6:])
}

// Token returns a hexadecimal token of n random bytes.
func Token(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Shared: shape of an id chosen by the client (registries, Git accounts, destinations).
var Shared = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
