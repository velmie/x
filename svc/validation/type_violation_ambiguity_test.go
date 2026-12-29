package validation_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/go-playground/validator/v10"
	"github.com/velmie/x/svc/apperror"

	"github.com/velmie/x/svc/validation"
)

type TypeBase struct {
	ID    int   `json:"id"`
	Same  int   `json:"same"`
	Lines int64 `json:"lines.0.quantity"`
}

type typeShadow struct {
	TypeBase
	ID    string `json:"id"`
	Total int    `json:"total"`
	total string
}

type typeDotted struct {
	Lines    []typeLine `json:"lines"`
	Literal  int64      `json:"lines.0.quantity"`
	Quantity int64      `json:"quantity"`
}

type typeDottedEmbedded struct {
	TypeBase
	Lines []typeLine `json:"lines"`
}

type typeEscaped struct {
	Slash int `json:"a/b"`
	Tilde int `json:"a~1b"`
}

type typeQuoted struct {
	Lower int    `json:"twin,string"`
	Upper int    `json:"TWIN"`
	Other string `json:"other,stringent"` //nolint:staticcheck // an unknown option is the test case
}

// typeNamedLikeEmbedded has a field with the name of an embedded struct.
type typeNamedLikeEmbedded struct {
	TypeBase
	Last TypeBase `json:"typebase"`
}

type TypeListed struct {
	Rows []int
}

type TypeTagged struct {
	Keys map[string]int `json:"Rows"`
}

// encoding/json fills the tagged field.
type typeTagWins struct {
	TypeListed
	TypeTagged
}

type TypeLeft struct {
	Code int
}

type TypeRight struct {
	Code int
}

// encoding/json ignores both fields Code of the embedded structs, so it fills CODE.
type typeConflict struct {
	TypeLeft
	TypeRight
	Upper int `json:"CODE"`
}

type TypeViaLeft struct{ TypeLeft }

type TypeViaRight struct{ TypeLeft }

type typeSameTwice struct {
	TypeViaLeft
	TypeViaRight
	Upper int `json:"CODE"`
}

type TypeCycle struct {
	*TypeCycle
	Quantity int `json:"quantity"`
}

type typeEmbeddedPointer struct {
	*TypeLeft
}

type typeNode struct {
	TypeLeft
	Kids     []typeNode `json:"kids"`
	Next     *typeNode  `json:"next"`
	Digit    *typeNode  `json:"1"`
	Quantity int        `json:"quantity"`
}

// The decoder names a field differently before and after Go 1.27, so not every version
// can name each of these fields. No version may name another field.
func TestTypeViolationAmbiguity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		root   any
		body   string
		want   apperror.Violation // the violation when the field is identified
		always bool               // every Go version identifies the field
	}{
		{
			name:   "embedded field with a hidden name",
			root:   &typeShadow{},
			body:   `{"id":5}`,
			want:   typeViolation("id", "string"),
			always: true,
		},
		{
			name:   "beside an unexported field with the name",
			root:   &typeShadow{total: "CANARY"},
			body:   `{"total":"CANARY"}`,
			want:   typeViolation("total", "integer"),
			always: true,
		},
		{
			name: "name like the path of an element",
			root: &typeDotted{},
			body: `{"lines.0.quantity":"CANARY"}`,
			want: typeViolation("lines.0.quantity", "integer"),
		},
		{
			name: "element with a path like a name",
			root: &typeDotted{},
			body: `{"lines":[{"quantity":"CANARY"}]}`,
		},
		{
			name:   "beside a name with dots",
			root:   &typeDotted{},
			body:   `{"quantity":"CANARY"}`,
			want:   typeViolation("quantity", "integer"),
			always: true,
		},
		{
			name: "embedded name like the path of an element",
			root: &typeDottedEmbedded{},
			body: `{"lines.0.quantity":"CANARY"}`,
			want: typeViolation("lines.0.quantity", "integer"),
		},
		{
			name: "name in another case like the path of an element",
			root: &typeDotted{},
			body: `{"LINES.0.quantity":"CANARY"}`,
			want: typeViolation("lines.0.quantity", "integer"),
		},
		{
			name: "field of an element of the same type",
			root: &typeNode{},
			body: `{"kids":[{"next":5}]}`,
			want: typeViolation("kids[0].next", "object"),
		},
		{
			name: "embedded struct in an element",
			root: &typeNode{},
			body: `{"kids":[{"Code":"CANARY"}]}`,
			want: typeViolation("kids[0].Code", "integer"),
		},
		{
			name: "field named like an element number",
			root: &typeNode{},
			body: `{"kids":[{"1":5}]}`,
			want: typeViolation("kids[0].1", "object"),
		},
		{
			name: "element with the number of a field name",
			root: &typeNode{},
			body: `{"kids":[{},5]}`,
			want: typeViolation("kids[1]", "object"),
		},
		{
			name:   "nested field of the same type",
			root:   &typeNode{},
			body:   `{"next":{"quantity":"CANARY"}}`,
			want:   typeViolation("next.quantity", "integer"),
			always: true,
		},
		{
			name: "pointer to an embedded struct",
			root: &typeEmbeddedPointer{},
			body: `{"Code":"CANARY"}`,
			want: typeViolation("Code", "integer"),
		},
		{
			name: "slash in a name",
			root: &typeEscaped{},
			body: `{"a/b":"CANARY"}`,
			want: typeViolation("a/b", "integer"),
		},
		{
			name: "name like an escaped slash",
			root: &typeEscaped{},
			body: `{"a~1b":"CANARY"}`,
			want: typeViolation("a~1b", "integer"),
		},
		{
			name: "quoted field beside another case",
			root: &typeQuoted{},
			body: `{"twin":5}`,
			want: typeViolation("twin", "string"),
		},
		{
			name:   "option that only starts like string",
			root:   &typeQuoted{},
			body:   `{"other":5}`,
			want:   typeViolation("other", "string"),
			always: true,
		},
		{
			name: "field named like an embedded struct",
			root: &typeNamedLikeEmbedded{},
			body: `{"same":"CANARY"}`,
			want: typeViolation("same", "integer"),
		},
		{
			name: "tag has priority",
			root: &typeTagWins{},
			body: `{"Rows":{"0":"CANARY"}}`,
		},
		{
			name: "conflicting names",
			root: &typeConflict{},
			body: `{"Code":"CANARY"}`,
			want: typeViolation("CODE", "integer"),
		},
		{
			name: "struct embedded twice",
			root: &typeSameTwice{},
			body: `{"Code":"CANARY"}`,
			want: typeViolation("CODE", "integer"),
		},
		{
			name:   "struct embedded in itself",
			root:   &TypeCycle{},
			body:   `{"quantity":"CANARY"}`,
			want:   typeViolation("quantity", "integer"),
			always: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validation.DecodeJSON([]byte(tc.body), tc.root, validator.New())
			violation, ok := validation.TypeViolation(tc.root, err)
			if tc.always && !ok || ok && violation != tc.want {
				t.Fatalf("violation = %#v, %v, want %#v; decoder: %v", violation, ok, tc.want, err)
			}
		})
	}
}

func typeViolation(field, param string) apperror.Violation {
	return apperror.Violation{
		Field: field,
		Rule:  apperror.RuleType,
		Param: param,
	}
}

func TestTypeViolationNil(t *testing.T) {
	var none *json.UnmarshalTypeError
	mismatch := &json.UnmarshalTypeError{
		Value:  "string",
		Type:   reflect.TypeFor[int64](),
		Struct: "typeRequest",
		Field:  "quantity",
	}
	for _, tc := range []struct {
		name string
		root any
		err  error
		ok   bool
	}{
		{name: "nil root", err: mismatch},
		{name: "nil error", root: &typeRequest{}},
		{name: "typed nil error", root: &typeRequest{}, err: none},
		{name: "no type", root: &typeRequest{}, err: &json.UnmarshalTypeError{Struct: "typeRequest", Field: "quantity"}},
		{name: "typed nil root", root: (*typeRequest)(nil), err: mismatch, ok: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			violation, ok := validation.TypeViolation(tc.root, tc.err)
			if ok != tc.ok || !ok && violation != (apperror.Violation{}) {
				t.Fatalf("violation = %#v, %v", violation, ok)
			}
		})
	}
}
