package main

import (
	"strings"

	"rsc.io/qr"
)

// qrQuiet is the light margin around a QR code, in modules.
const qrQuiet = 2

// qrText draws s as a QR code in Unicode half blocks, two module rows per
// line. Dark modules are drawn: on a light terminal the code reads as
// printed, on a dark one inverted, which phone cameras read as well.
func qrText(s string) (string, error) {
	code, err := qr.Encode(s, qr.L)
	if err != nil {
		return "", err
	}
	dark := func(x, y int) bool { return x >= 0 && y >= 0 && x < code.Size && y < code.Size && code.Black(x, y) }
	var b strings.Builder
	for y := -qrQuiet; y < code.Size+qrQuiet; y += 2 {
		for x := -qrQuiet; x < code.Size+qrQuiet; x++ {
			switch top, bottom := dark(x, y), dark(x, y+1); {
			case top && bottom:
				b.WriteRune('█')
			case top:
				b.WriteRune('▀')
			case bottom:
				b.WriteRune('▄')
			default:
				b.WriteByte(' ')
			}
		}
		b.WriteByte('\n')
	}
	return b.String(), nil
}
