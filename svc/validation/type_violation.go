package validation

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/velmie/x/svc/apperror"
)

// TypeViolation names the field of a JSON type error returned by DecodeJSON.
// root must have the destination's type, a named struct, as a value or pointer.
//
// Field is the path that Violations gives for the same field when names come from
// FieldNames("json"). Rule is apperror.RuleType. Param is the expected type:
// string, integer, number, boolean, array or object. The rejected value is omitted.
//
// It returns false for other errors, for a nil root, and when the field is not certain:
// in a map, in a type with its own UnmarshalJSON except time.Time, or where names of
// fields conflict.
// A type with its own UnmarshalJSON must not decode a type with root's name: their
// paths cannot be told apart.
func TypeViolation(root any, err error) (apperror.Violation, bool) {
	var none apperror.Violation
	var mismatch *json.UnmarshalTypeError
	if root == nil || !errors.As(err, &mismatch) || mismatch == nil || mismatch.Type == nil {
		return none, false
	}
	typ := indirectType(reflect.TypeOf(root))
	// The path from a nested UnmarshalJSON starts at the type decoded there, not at root.
	if typ.Name() == "" || typ.Name() != mismatch.Struct {
		return none, false
	}
	// Go 1.27 writes "/" and "~" in a name as "~1" and "~0", earlier versions do not.
	if strings.Contains(mismatch.Field, "~") {
		return none, false
	}
	// Field alone is not enough: it can have the name in another case, the Go name of an
	// embedded struct (before Go 1.27), or a map key that looks like an element number.
	path := ""
	for _, segment := range strings.Split(mismatch.Field, ".") {
		_, indexErr := strconv.Atoi(segment)
		switch kind := typ.Kind(); {
		case jsonType(typ) == "":
			return none, false
		case kind == reflect.Struct:
			field, ok := jsonField(typ, segment)
			if !ok {
				return none, false
			}
			path = strings.TrimPrefix(path+"."+FieldNames("json")(field), ".")
			typ = indirectType(field.Type)
		case (kind == reflect.Slice || kind == reflect.Array) && indexErr == nil:
			typ = indirectType(typ.Elem())
			if typ.Kind() == reflect.Struct {
				// Without element numbers (before Go 1.27) it is a field of the element.
				if _, named := jsonField(typ, segment); named {
					return none, false
				}
			}
			path += "[" + segment + "]"
		default:
			return none, false
		}
	}
	expected := jsonType(typ)
	// Another type means that the path stops before the rejected value. A rejected
	// string where a string is expected has a wrong format, not a wrong type.
	if typ != indirectType(mismatch.Type) || expected == "" || expected == mismatch.Value {
		return none, false
	}
	return apperror.Violation{Field: path, Rule: apperror.RuleType, Param: expected}, true
}

func indirectType(typ reflect.Type) reflect.Type {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	return typ
}

// jsonField finds the only field that a path segment can mean: the least nested one with
// exactly this JSON name, or else the only one whose name differs in case.
// With the ",string" option the Go type is not the JSON type, so such a field is not found.
func jsonField(typ reflect.Type, name string) (none reflect.StructField, ok bool) {
	var exact, folded []reflect.StructField
	seen := map[reflect.Type]bool{typ: true}
	for level := []reflect.Type{typ}; len(level) > 0; {
		hidden := len(exact) > 0
		var embedded []reflect.Type
		for _, owner := range level {
			for i := range owner.NumField() {
				field := owner.Field(i)
				declared := FieldNames("json")(field)
				start, _, dotted := strings.Cut(declared, ".")
				switch {
				case declared == "" && field.Name == name, dotted && strings.EqualFold(start, name):
					return none, false // the segment can be an embedded struct or a part of a name
				case declared == "":
					if next := indirectType(field.Type); !seen[next] {
						embedded = append(embedded, next)
					}
				case !field.IsExported():
				case declared == name && !hidden:
					exact = append(exact, field)
				case strings.EqualFold(declared, name):
					folded = append(folded, field)
				}
			}
		}
		for _, next := range embedded {
			seen[next] = true
		}
		level = embedded
	}
	found := exact
	if len(found) == 0 {
		found = folded
	}
	if len(found) != 1 || slices.Contains(strings.Split(found[0].Tag.Get("json"), ",")[1:], "string") {
		return none, false
	}
	return found[0], true
}

// jsonType names the JSON type of a Go type, with the scalar names of DecodeQuery.
// It is empty for an interface and, except time.Time, for a type with its own UnmarshalJSON.
func jsonType(typ reflect.Type) string {
	switch kind := typ.Kind(); {
	case typ == reflect.TypeFor[time.Time]():
		typ = reflect.TypeFor[string]()
	case kind == reflect.Interface, reflect.PointerTo(typ).Implements(reflect.TypeFor[json.Unmarshaler]()):
		return ""
	case typ == reflect.TypeFor[json.Number]():
		typ = reflect.TypeFor[float64]()
	case queryTextType(typ), kind == reflect.Slice && typ.Elem().Kind() == reflect.Uint8:
		typ = reflect.TypeFor[string]()
	case kind == reflect.Slice, kind == reflect.Array:
		return "array"
	case kind == reflect.Struct, kind == reflect.Map:
		return "object"
	}
	expected, _, _ := queryType(typ, "")
	return expected
}
