// Package casedir names the store directory inside a case folder and the
// host login name that tells one engineer's store from another's.
package casedir

import (
	"os"
	"os/user"
	"regexp"
	"strings"
)

// DirName is the store's directory name under the engineer's home
// directory (.compa) and the unsuffixed fallback inside a case folder.
const DirName = ".compa"

// loginPattern bounds the login name in a case folder's store directory:
// one path component, no separators.
var loginPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// Name is the store directory's name inside a case folder: DirName and the
// engineer's login, so engineers sharing the folder each keep a private
// store of their own. A login that cannot name one path component falls
// back to DirName.
func Name(login string) string {
	if !loginPattern.MatchString(login) {
		return DirName
	}
	return DirName + "-" + login
}

// IsStoreDir reports whether name is a case store's directory name: the
// unsuffixed DirName or DirName with a login suffix. Collection refuses
// them all at the artifact root, whichever engineer's they are.
func IsStoreDir(name string) bool {
	return name == DirName || strings.HasPrefix(name, DirName+"-")
}

// LoginName is the host login name, the engineer's identity on the host.
func LoginName() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	for _, k := range []string{"USER", "LOGNAME"} {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}
