package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
)

// createBodyDigest identifies a create's body by what the caller asked for, so
// that a repeat of an idempotency key can be told from a second request under it
// (muster #758).
//
// Two bodies read the same when they ask for the same thing: key order and white
// space do not matter, a member this service does not know is ignored as it is
// by the create itself, and a field left out is the same as its zero value or an
// empty list. remoteControl and statusLinePlanLimits keep the difference between
// absent and false, which they treat differently. Only the fields that are set
// take part, so a field added to the body later does not change what an earlier
// request reads as.
func createBodyDigest(body createSessionBody) (string, error) {
	v := reflect.ValueOf(body)
	set := map[string]any{}
	for i := range v.NumField() {
		f, field := v.Type().Field(i), v.Field(i)
		if !f.IsExported() || unsetBodyField(field) {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		set[name] = field.Interface()
	}
	raw, err := json.Marshal(set)
	if err != nil {
		return "", err
	}
	// Read back and written again: that orders the keys inside settings, which
	// is carried as the caller wrote it. Numbers keep their spelling.
	var doc any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return "", err
	}
	canonical, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// unsetBodyField reports whether a field asks for nothing.
func unsetBodyField(v reflect.Value) bool {
	if raw, ok := v.Interface().(json.RawMessage); ok {
		return len(raw) == 0 || string(raw) == "null"
	}
	switch v.Kind() {
	case reflect.Slice, reflect.Map:
		return v.Len() == 0
	}
	return v.IsZero()
}
