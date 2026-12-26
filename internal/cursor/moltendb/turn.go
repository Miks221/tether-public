package moltendb

import (
	"errors"

	"google.golang.org/protobuf/encoding/protowire"
)

// TurnKind is what a turn block holds.
type TurnKind int

const (
	TurnUnknown TurnKind = iota
	TurnAgent            // a user message and the agent's steps
	TurnShell            // a command the person ran
)

// Turn is a decoded turn block. User, Steps and Command are the raw field
// values: a 32-byte block id or the block itself.
type Turn struct {
	Kind      TurnKind
	User      []byte
	Steps     [][]byte
	MoreSteps int // steps past the cap, not kept
	Gap       int // where in Steps the ones not kept were, when MoreSteps > 0
	Command   []byte
}

// keepHead is the part of the step cap that goes to a turn's first steps;
// the rest goes to its last ones, where the turn's answer is.
func keepHead(maxSteps int) int { return maxSteps / 4 }

// Bounds of the protobuf walk of one block.
const (
	maxDepth  = 4
	maxFields = 4096
)

var errTurn = errors.New("moltendb: undecodable turn")

// DecodeTurn decodes a turn block laid out as f, keeping at most maxSteps
// steps: past that, its first ones and its last ones, with Gap where the
// others were. It never panics and never allocates more than b holds:
// values are sub-slices of b. Groups, a truncated value, more than maxFields
// fields or a block of neither kind are errors.
func DecodeTurn(f TurnFields, b []byte, maxSteps int) (Turn, error) {
	var t Turn
	head := keepHead(maxSteps)
	var tail [][]byte // a ring of the last maxSteps-head steps past the head
	next := 0
	fields := maxFields
	err := walk(b, 1, &fields, func(num protowire.Number, v []byte, depth int) error {
		switch {
		case int(num) == f.Agent && t.Kind != TurnShell:
			t.Kind = TurnAgent
			return walk(v, depth+1, &fields, func(num protowire.Number, v []byte, _ int) error {
				switch int(num) {
				case f.AgentUser:
					t.User = v
				case f.AgentSteps:
					switch {
					case len(t.Steps) < head:
						t.Steps = append(t.Steps, v)
					case len(tail) < maxSteps-head:
						tail = append(tail, v)
					case len(tail) == 0:
						t.MoreSteps++
					default:
						tail[next] = v
						next = (next + 1) % len(tail)
						t.MoreSteps++
					}
				}
				return nil
			})
		case int(num) == f.Shell && t.Kind != TurnAgent:
			t.Kind = TurnShell
			return walk(v, depth+1, &fields, func(num protowire.Number, v []byte, _ int) error {
				if int(num) == f.ShellCommand {
					t.Command = v
				}
				return nil
			})
		}
		return nil
	})
	if err != nil {
		return Turn{}, err
	}
	if t.Kind == TurnUnknown {
		return Turn{}, errTurn
	}
	t.Gap = len(t.Steps)
	t.Steps = append(append(t.Steps, tail[next:]...), tail[:next]...)
	return t, nil
}

// walk visits the length-delimited fields of the message b at depth; other
// scalar fields are skipped, groups refused. fields counts down every field
// of the whole walk.
func walk(b []byte, depth int, fields *int, visit func(num protowire.Number, v []byte, depth int) error) error {
	if depth > maxDepth {
		return errTurn
	}
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return errTurn
		}
		b = b[n:]
		if *fields--; *fields < 0 {
			return errTurn
		}
		switch typ {
		case protowire.BytesType:
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return errTurn
			}
			b = b[n:]
			if err := visit(num, v, depth); err != nil {
				return err
			}
		case protowire.VarintType, protowire.Fixed32Type, protowire.Fixed64Type:
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return errTurn
			}
			b = b[n:]
		default:
			return errTurn
		}
	}
	return nil
}
