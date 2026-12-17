package context

import (
	"time"
)

func sameDate(a, b time.Time) bool {
	by, bm, bd := b.Date()
	return sameDateYMD(a, by, bm, bd)
}

func sameDateYMD(a time.Time, y int, m time.Month, d int) bool {
	ay, am, ad := a.Date()
	return ay == y && am == m && ad == d
}

type missingDepError struct {
	name string
}

func (e missingDepError) Error() string {
	return "context: missing dependency: " + e.name
}

func errMissing(name string) error {
	return missingDepError{name: name}
}

type invalidArgError struct {
	msg string
}

func (e invalidArgError) Error() string {
	return "context: " + e.msg
}

func errInvalid(msg string) error {
	return invalidArgError{msg: msg}
}

// sessionKey renders a session's date as a cache key.
func sessionKey(session time.Time) string {
	return session.Format("2006-01-02")
}
