package server

import (
	"errors"
	"fmt"
	"net"
	"strings"

	"flint-kv/internal/store"
)

// handleLine runs one command and returns the response line.
// A blank line returns an empty string, and the caller writes nothing.
//
// The key is one word. A SET value is the rest of the line and may contain
// spaces. Leading and trailing whitespace is trimmed. A value that contains
// a newline cannot be returned on one line, so GET reports an error.
func handleLine(db *store.DB, line string) string {
	line = strings.TrimSpace(line)
	if line == "" {
		return ""
	}
	cmd, rest, _ := strings.Cut(line, " ")
	rest = strings.TrimSpace(rest)
	switch strings.ToUpper(cmd) {
	case "SET":
		return cmdSet(db, rest)
	case "GET":
		return cmdGet(db, rest)
	case "DEL":
		return cmdDel(db, rest)
	case "LIST":
		if rest != "" {
			return "ERR usage: LIST"
		}
		return cmdList(db)
	case "COMPACT":
		if rest != "" {
			return "ERR usage: COMPACT"
		}
		if err := db.Compact(); err != nil {
			return errText(err)
		}
		return "OK"
	case "PING":
		if rest != "" {
			return "ERR usage: PING"
		}
		return "PONG"
	default:
		return "ERR unknown command"
	}
}

func cmdSet(db *store.DB, rest string) string {
	key, val, ok := strings.Cut(rest, " ")
	if key == "" {
		return "ERR usage: SET key value"
	}
	if ok {
		val = strings.TrimSpace(val)
	}
	if err := db.Put([]byte(key), []byte(val)); err != nil {
		return errText(err)
	}
	return "OK"
}

func cmdGet(db *store.DB, rest string) string {
	key, extra, found := strings.Cut(rest, " ")
	if key == "" || (found && strings.TrimSpace(extra) != "") {
		return "ERR usage: GET key"
	}
	val, err := db.Get([]byte(key))
	if errors.Is(err, store.ErrNotFound) {
		return "NOT_FOUND"
	}
	if err != nil {
		return errText(err)
	}
	if strings.ContainsAny(string(val), "\r\n") {
		return "ERR value contains a newline"
	}
	return "VALUE " + string(val)
}

func cmdDel(db *store.DB, rest string) string {
	key, extra, found := strings.Cut(rest, " ")
	if key == "" || (found && strings.TrimSpace(extra) != "") {
		return "ERR usage: DEL key"
	}
	if err := db.Delete([]byte(key)); err != nil {
		return errText(err)
	}
	return "OK"
}

func cmdList(db *store.DB) string {
	keys, err := db.Keys()
	if err != nil {
		return errText(err)
	}
	parts := make([]string, len(keys))
	for i, k := range keys {
		s := string(k)
		if strings.ContainsAny(s, " \t\r\n") {
			return "ERR key contains whitespace"
		}
		parts[i] = s
	}
	if len(parts) == 0 {
		return "KEYS"
	}
	return "KEYS " + strings.Join(parts, " ")
}

func errText(err error) string {
	msg := strings.ReplaceAll(err.Error(), "\n", " ")
	msg = strings.ReplaceAll(msg, "\r", " ")
	return "ERR " + msg
}

// requireLoopback rejects hosts that would be reachable off this machine.
// localhost is allowed by name. Anything else must be a loopback IP.
func requireLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("server: %w", err)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("server: %s is not a loopback address", addr)
	}
	return nil
}
