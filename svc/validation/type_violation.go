package validation

import (
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"

	"github.com/velmie/x/svc/apperror"
)

// TypeViolation names the field of a JSON type error returned by DecodeJSON.
// root must have the destination's type, a named struct, as a value or pointer.
//
// Field is the path that Violations gives for the same field when names come from
// FieldNames("json"). Rule is apperror.RuleType. Param is the expected type:
// string, integer, number, boolean, array or object. The rejected value is omitted.
//
// It returns false for other errors and when encoding/json does not identify the
// field, for example in a map or in a type with its own UnmarshalJSON. Such a type
// must not decode a type with root's name: their paths cannot be told apart.
func TypeViolation(root any, err error) (apperror.Violation, bool) {
	var none apperror.Violation
	var mismatch *json.UnmarshalTypeError
	if !errors.As(err, &mismatch) || mismatch.Field == "" || mismatch.Type == nil {
		return none, false
	}
	typ := indirectType(reflect.TypeOf(root))
	// The path from a nested UnmarshalJSON starts at the type decoded there, not at root.
	if typ.Name() == "" || typ.Name() != mismatch.Struct {
		return none, false
	}
	path := ""
	for _, segment := range strings.Split(mismatch.Field, ".") {
		_, indexErr := strconv.Atoi(segment)
		switch kind := typ.Kind(); {
		case reflect.PointerTo(typ).Implements(reflect.TypeFor[json.Unmarshaler]()):
			return none, false
		case kind == reflect.Struct:
			field, ok := jsonField(typ, segment)
			if !ok {
				return none, false
			}
			path = strings.TrimPrefix(path+"."+FieldNames("json")(field), ".")
			typ = indirectType(field.Type)
		case (kind == reflect.Slice || kind == reflect.Array) && indexErr == nil:
			path += "[" + segment + "]"
			typ = indirectType(typ.Elem())
		default:
			return none, false
		}
	}
	expected := jsonType(typ)
	// Another type means that the path stops before the rejected value. A rejected
	// string where a string is expected has a wrong format, not a wrong type. An
	// interface has no JSON type to name.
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

// jsonField finds a field by its JSON name, or by the only name that differs in case.
// It skips the ",string" option, with which the Go type is not the JSON type.
func jsonField(typ reflect.Type, name string) (found reflect.StructField, ok bool) {
	for _, field := range jsonFields(typ) {
		declared := FieldNames("json")(field)
		if !field.IsExported() || !strings.EqualFold(declared, name) || strings.Contains(field.Tag.Get("json"), ",string") {
			continue
		}
		if declared == name {
			return field, true
		}
		found, ok = field, found.Name == ""
	}
	return found, ok
}

// jsonFields lists the fields of a struct, then the fields of its embedded structs level by level.
// reflect.VisibleFields hides a field that has the name of its embedded struct.
func jsonFields(typ reflect.Type) (fields []reflect.StructField) {
	seen := map[reflect.Type]bool{}
	for owners := []reflect.Type{typ}; len(owners) > 0; owners = owners[1:] {
		if seen[owners[0]] {
			continue
		}
		seen[owners[0]] = true
		for i := range owners[0].NumField() {
			field := owners[0].Field(i)
			if FieldNames("json")(field) == "" {
				owners = append(owners, indirectType(field.Type))
				continue
			}
			fields = append(fields, field)
		}
	}
	return fields
}

// jsonType names the JSON type of a Go type, with the scalar names of DecodeQuery.
func jsonType(typ reflect.Type) string {
	switch kind := typ.Kind(); {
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
