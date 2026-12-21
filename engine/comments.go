package engine

import "github.com/lowmagic/compa-engine/internal/store"

// LoginName is the host login name, which records what the engineer did,
// such as an override: the only identity the engine has. It also names the
// engineer's store inside a shared case folder.
func LoginName() string {
	return store.LoginName()
}
