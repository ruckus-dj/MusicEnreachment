package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

func canonicalFallbackJSON(raw json.RawMessage) (json.RawMessage, error) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("JSON has trailing data")
	}
	return json.Marshal(value)
}
