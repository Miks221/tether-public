package identity

import "strings"

// shortAlphabet is the unpadded base32 alphabet DeviceID uses. Digits 0, 1,
// 8 and 9 are not in it.
const shortAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"

// ShortIDs maps each well-formed device id to its short number.
//
// The pairing code is not kept, so the short number is not taken from it.
// It is the shortest suffix of the 24-character id body that is at least 4
// characters and unique among the suffixes of that same length of every
// well-formed id in the set. Two different well-formed ids differ somewhere
// in those 24 characters, so the lengthening ends. A short number can grow
// when a colliding id joins the set and shrink when it leaves; callers match
// the current value exactly and never a shorter prefix.
//
// Malformed ids are omitted. Duplicate ids collapse to one. The result does
// not depend on the order of ids.
func ShortIDs(ids []string) map[string]string {
	bodies := map[string]string{}
	for _, id := range ids {
		body, ok := deviceBody(id)
		if !ok {
			continue
		}
		bodies[id] = body
	}
	out := make(map[string]string, len(bodies))
	for n := 4; n <= 24; n++ {
		count := map[string]int{}
		for _, body := range bodies {
			count[body[len(body)-n:]]++
		}
		for id, body := range bodies {
			if _, done := out[id]; done {
				continue
			}
			suf := body[len(body)-n:]
			if count[suf] == 1 {
				out[id] = suf
			}
		}
	}
	return out
}

func deviceBody(id string) (string, bool) {
	const prefix = "dev_"
	if len(id) != len(prefix)+24 || !strings.HasPrefix(id, prefix) {
		return "", false
	}
	body := id[len(prefix):]
	for i := 0; i < len(body); i++ {
		if !strings.ContainsRune(shortAlphabet, rune(body[i])) {
			return "", false
		}
	}
	return body, true
}
