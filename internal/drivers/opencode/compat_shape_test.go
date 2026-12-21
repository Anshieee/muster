package opencode

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// TestOpencodeShapesMatchWireTypes holds every pinned shape to the wire struct
// it stands for. A shape is the subset the driver decodes, so the test checks
// two things at once: that the shape names exactly the fields the struct
// decodes (a field renamed on the struct must be renamed in the shape), and
// that each pinned kind is the kind the struct's Go type assumes (a field
// retyped on the struct must be retyped in the shape). Without this, a pinned
// shape could drift from the decoder it certifies and quietly pass a runtime
// the driver can no longer read.
func TestOpencodeShapesMatchWireTypes(t *testing.T) {
	rawMessage := reflect.TypeOf(json.RawMessage(nil))
	cases := []struct {
		name string
		node shapeNode
		typ  reflect.Type
	}{
		{"shapeSession", shapeSession, reflect.TypeOf(wireSession{})},
		{"shapeStatus", shapeStatus, reflect.TypeOf(wireStatus{})},
		{"shapeTokens", shapeTokens, reflect.TypeOf(wireTokens{})},
		{"shapeMessageInfo", shapeMessageInfo, reflect.TypeOf(wireMessageInfo{})},
		{"shapePart", shapePart, reflect.TypeOf(wirePart{})},
		{"shapeMessageList", shapeMessageList, reflect.TypeOf([]wireMessage{})},
		{"shapePermissionList", shapePermissionList, reflect.TypeOf([]wirePermissionAsk{})},
		{"shapeAgentList", shapeAgentList, reflect.TypeOf([]wireAgent{})},
		{"shapeProviders", shapeProviders, reflect.TypeOf(wireProviders{})},
		{"shapeConfig", shapeConfig, reflect.TypeOf(wireConfig{})},
		{"shapeEvent", shapeEvent, reflect.TypeOf(busEvent{})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := shapeMatchesType(tc.node, tc.typ, rawMessage, tc.name); err != "" {
				t.Error(err)
			}
		})
	}
}

// shapeMatchesType returns a description of the first mismatch, or "".
func shapeMatchesType(n shapeNode, typ reflect.Type, rawMessage reflect.Type, path string) string {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if n.kind == "" {
		return "" // an unpinned value accepts any type
	}
	if typ == rawMessage {
		if n.kind != kindObject {
			return fmt.Sprintf("%s: shape is %s, but the field is json.RawMessage (any object)", path, n.kind)
		}
		return ""
	}
	switch n.kind {
	case kindObject:
		if len(n.fields) == 0 {
			// An object whose fields the driver does not name: any struct or map.
			if typ.Kind() != reflect.Struct && typ.Kind() != reflect.Map {
				return fmt.Sprintf("%s: shape is an object, but the field is %s", path, typ)
			}
			return ""
		}
		if typ.Kind() != reflect.Struct {
			return fmt.Sprintf("%s: shape is an object, but the field is %s", path, typ)
		}
		have, err := structFields(typ)
		if err != "" {
			return path + ": " + err
		}
		for _, f := range n.fields {
			ft, ok := have[f.name]
			if !ok {
				return fmt.Sprintf("%s: the shape names %q, which the struct does not decode", path, f.name)
			}
			if d := shapeMatchesType(f.node, ft, rawMessage, path+"."+f.name); d != "" {
				return d
			}
		}
		pinned := map[string]bool{}
		for _, f := range n.fields {
			pinned[f.name] = true
		}
		for name := range have {
			if !pinned[name] {
				return fmt.Sprintf("%s: the struct decodes %q, which the shape does not pin", path, name)
			}
		}
		return ""
	case kindArray:
		if typ.Kind() != reflect.Slice && typ.Kind() != reflect.Array {
			return fmt.Sprintf("%s: shape is an array, but the field is %s", path, typ)
		}
		return shapeMatchesType(*n.elem, typ.Elem(), rawMessage, path+"[]")
	case kindString:
		if typ.Kind() != reflect.String {
			return fmt.Sprintf("%s: shape is a string, but the field is %s", path, typ)
		}
	case kindInteger:
		if !isIntKind(typ.Kind()) {
			return fmt.Sprintf("%s: shape is an integer, but the field is %s", path, typ)
		}
	case kindNumber:
		if typ.Kind() != reflect.Float32 && typ.Kind() != reflect.Float64 {
			return fmt.Sprintf("%s: shape is a number, but the field is %s", path, typ)
		}
	case kindBoolean:
		if typ.Kind() != reflect.Bool {
			return fmt.Sprintf("%s: shape is a boolean, but the field is %s", path, typ)
		}
	default:
		return fmt.Sprintf("%s: unknown shape kind %q", path, n.kind)
	}
	return ""
}

// structFields maps a struct's wire field names (their json tags) to their
// types. A field with no json tag is an error: the wire structs name every
// field explicitly, and a shape cannot pin a name the struct does not state.
func structFields(typ reflect.Type) (map[string]reflect.Type, string) {
	out := map[string]reflect.Type{}
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		tag := f.Tag.Get("json")
		if tag == "" {
			return nil, fmt.Sprintf("field %s has no json tag", f.Name)
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "-" || name == "" {
			continue
		}
		out[name] = f.Type
	}
	return out, ""
}

// isIntKind reports whether k is a signed or unsigned integer kind.
func isIntKind(k reflect.Kind) bool {
	switch k {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	}
	return false
}
