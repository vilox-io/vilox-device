package contracts

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"strconv"
	"strings"
)

var ErrJSONTrailingData = errors.New("INVALID_JSON_TRAILING_DATA")

// DecodeJSON retains exact JSON numbers across durable and RPC boundaries.
// Trailing data is rejected rather than interpreting only a valid prefix.
func DecodeJSON(data []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return ErrJSONTrailingData
	}
	return nil
}

func JSONInteger(value any) (int64, bool) {
	// These concrete types have no custom JSON encoding. Only accept a
	// Number directly when it is already a canonical decimal integer.
	switch n := value.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		if len(n) > 64 || strings.ContainsAny(string(n), ".eE") {
			break
		}
		if v, err := n.Int64(); err == nil && strconv.FormatInt(v, 10) == string(n) {
			return v, true
		}
	}
	raw, err := json.Marshal(value)
	if err != nil || len(raw) > 64 {
		return 0, false
	}
	if index := strings.IndexAny(string(raw), "eE"); index >= 0 {
		exponent, err := strconv.Atoi(string(raw[index+1:]))
		if err != nil || exponent < -64 || exponent > 64 {
			return 0, false
		}
	}
	number, ok := new(big.Rat).SetString(string(raw))
	if !ok || !number.IsInt() || !number.Num().IsInt64() {
		return 0, false
	}
	return number.Num().Int64(), true
}
