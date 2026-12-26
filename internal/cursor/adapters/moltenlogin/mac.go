package moltenlogin

import (
	"crypto/hmac"
	"crypto/sha256"
	"strconv"
)

// Name is the feature that embeds this protocol. The 3.32.25 patch uses
// the same string.
const Name = "molten-login"

// Client and node MAC bodies share one layout with login.cjs. The prefixes
// differ, so a client proof is not a server proof. The nonce line is only
// on the node proof.
func ClientSum(key []byte, protocol int, role, challenge string) []byte {
	return macSum(key, "tether-molten-login/client\n"+strconv.Itoa(protocol)+"\n"+role+"\n"+challenge+"\n")
}

func NodeSum(key []byte, protocol int, role, challenge, nonce string) []byte {
	return macSum(key, "tether-molten-login/node\n"+strconv.Itoa(protocol)+"\n"+role+"\n"+challenge+"\n"+nonce+"\n")
}

func macSum(key []byte, body string) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write([]byte(body))
	return m.Sum(nil)
}

// Allows is the op a role may receive. Anything else closes the connection.
// session.deliver is accepted as a frame and is not interpreted here.
func Allows(role, op string) bool {
	switch role {
	case "engine":
		return op == "begin" || op == "state" || op == "cancel"
	case "workbench", "host":
		return op == "session.deliver"
	default:
		return false
	}
}

// KnownRole is the handshake allowlist. An unknown role gets no proof.
func KnownRole(role string) bool {
	return role == "engine" || role == "workbench" || role == "host"
}

// Keyed reports whether turning the name on keeps molten-login.key.
func Keyed(name string) bool {
	return name == Name || name == "token-deliver"
}
