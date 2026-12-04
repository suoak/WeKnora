package mcpserver

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

type personalCancelID struct {
	kind  byte
	value string
}

// Preserve JSON ID type and exact numeric value without float64 or exponent
// expansion. Input length remains bounded by the existing HTTP body limits.
func parsePersonalCancelID(raw json.RawMessage) (personalCancelID, bool) {
	if !utf8.Valid(raw) {
		return personalCancelID{}, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return personalCancelID{}, false
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return personalCancelID{}, false
	}
	switch value := value.(type) {
	case string:
		return personalCancelID{'s', value}, true
	case json.Number:
		return personalCancelID{'n', personalDecimalID(string(value))}, true
	default:
		return personalCancelID{}, false
	}
}

func personalDecimalID(raw string) string {
	negative := strings.HasPrefix(raw, "-")
	if negative {
		raw = raw[1:]
	}
	exponent := "0"
	if i := strings.IndexAny(raw, "eE"); i >= 0 {
		exponent, raw = raw[i+1:], raw[:i]
	}
	fraction := 0
	if i := strings.IndexByte(raw, '.'); i >= 0 {
		fraction = len(raw) - i - 1
		raw = raw[:i] + raw[i+1:]
	}
	raw = strings.TrimLeft(raw, "0")
	if raw == "" {
		return "0e0"
	}
	digits := strings.TrimRight(raw, "0")
	exponent = personalAddSignedDecimal(exponent, strconv.Itoa(len(raw)-len(digits)-fraction))
	if negative {
		digits = "-" + digits
	}
	return digits + "e" + exponent
}

func personalSignedDigits(value string) (bool, string) {
	negative := strings.HasPrefix(value, "-")
	value = strings.TrimPrefix(strings.TrimPrefix(value, "-"), "+")
	value = strings.TrimLeft(value, "0")
	if value == "" {
		return false, "0"
	}
	return negative, value
}

// Linear decimal arithmetic handles even very long exponent text without
// allocating its represented power of ten or parsing a giant big.Int.
func personalAddSignedDecimal(left, right string) string {
	ln, l := personalSignedDigits(left)
	rn, r := personalSignedDigits(right)
	negative := ln
	var digits string
	if ln == rn {
		buffer := make([]byte, max(len(l), len(r))+1)
		carry := 0
		for i, j, k := len(l)-1, len(r)-1, len(buffer)-1; k >= 0; k-- {
			value := carry
			if i >= 0 {
				value += int(l[i] - '0')
				i--
			}
			if j >= 0 {
				value += int(r[j] - '0')
				j--
			}
			buffer[k] = byte(value%10) + '0'
			carry = value / 10
		}
		digits = strings.TrimLeft(string(buffer), "0")
	} else {
		if len(l) < len(r) || len(l) == len(r) && l < r {
			l, r = r, l
			negative = rn
		}
		buffer := make([]byte, len(l))
		borrow := 0
		for i, j := len(l)-1, len(r)-1; i >= 0; i-- {
			value := int(l[i]-'0') - borrow
			if j >= 0 {
				value -= int(r[j] - '0')
				j--
			}
			borrow = 0
			if value < 0 {
				value += 10
				borrow = 1
			}
			buffer[i] = byte(value) + '0'
		}
		digits = strings.TrimLeft(string(buffer), "0")
	}
	if digits == "" {
		return "0"
	}
	if negative {
		return "-" + digits
	}
	return digits
}
