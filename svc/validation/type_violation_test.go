package validation_test

import (
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-playground/validator/v10"
	"github.com/velmie/x/svc/apperror"

	"github.com/velmie/x/svc/validation"
)

type typeLine struct {
	Quantity int64  `json:"quantity"`
	Discount *uint8 `json:"discount"`
}

type typeAudit struct {
	Source string `json:"source"`
}

// typeWindow decodes a type that has the same field as typeRequest.
type typeWindow struct {
	line typeLine
}

func (w *typeWindow) UnmarshalJSON(data []byte) error {
	return json.Unmarshal(data, &w.line)
}

// typeAnonymousWindow does the same with a type that has no name.
type typeAnonymousWindow struct {
	Quantity int64 `json:"quantity"`
}

func (w *typeAnonymousWindow) UnmarshalJSON(data []byte) error {
	var wire struct {
		Quantity int64 `json:"quantity"`
	}
	err := json.Unmarshal(data, &wire)
	w.Quantity = wire.Quantity
	return err
}

type typeCode struct {
	text string
}

func (c *typeCode) UnmarshalText(text []byte) error {
	c.text = string(text)
	return nil
}

// TypeNotes has a field with its own name.
type TypeNotes struct {
	TypeNotes []string `json:"notes"`
}

type typeRequest struct {
	Quantity  int64                    `json:"quantity"`
	Price     float64                  `json:"price"`
	Active    bool                     `json:"active"`
	Lines     []typeLine               `json:"lines"`
	Optional  *[]*typeLine             `json:"optional"`
	Grid      [2][]int                 `json:"grid"`
	Audit     *typeAudit               `json:"audit"`
	Code      typeCode                 `json:"code"`
	Image     []byte                   `json:"image"`
	Window    typeWindow               `json:"window"`
	Anonymous typeAnonymousWindow      `json:"anonymous"`
	Limits    map[string]typeLine      `json:"limits"`
	Counts    map[string]int           `json:"counts"`
	Quoted    int                      `json:"quoted,string"`
	Amount    json.Number              `json:"amount"`
	Created   time.Time                `json:"created"`
	Dotted    int                      `json:"a.b"`
	Lower     int                      `json:"twin"`
	Upper     int                      `json:"TWIN"`
	Extra     any                      `json:"extra"`
	Label     fmt.Stringer             `json:"label"`
	Text      encoding.TextUnmarshaler `json:"text"`
	Pointer   *typeCode                `json:"pointer"`
	Untagged  int
	typeAudit
	TypeNotes
}

// Go 1.27 reports the whole path of a type error, including element numbers.
func reportsWholePath() bool {
	var mismatch *json.UnmarshalTypeError
	err := json.Unmarshal([]byte(`{"lines":[{"quantity":"1"}]}`), &typeRequest{})
	return errors.As(err, &mismatch) && mismatch.Field == "lines.0.quantity"
}

func TestTypeViolation(t *testing.T) {
	wholePath := reportsWholePath()
	for _, tc := range []struct {
		name   string
		body   string
		field  string
		param  string
		nested bool // Before Go 1.27 the field is not identified.
	}{
		{name: "string for integer", body: `{"quantity":"CANARY"}`, field: "quantity", param: "integer"},
		{name: "fraction for integer", body: `{"quantity":1.5}`, field: "quantity", param: "integer"},
		{name: "integer out of range", body: `{"quantity":9223372036854775808}`, field: "quantity", param: "integer"},
		{name: "string for number", body: `{"price":"CANARY"}`, field: "price", param: "number"},
		{name: "number for boolean", body: `{"active":1}`, field: "active", param: "boolean"},
		{name: "scalar for array", body: `{"lines":"CANARY"}`, field: "lines", param: "array"},
		{name: "object for array", body: `{"optional":{}}`, field: "optional", param: "array"},
		{name: "scalar for object", body: `{"audit":7}`, field: "audit", param: "object"},
		{name: "array for map", body: `{"limits":[]}`, field: "limits", param: "object"},
		{name: "number for text type", body: `{"code":5}`, field: "code", param: "string"},
		{name: "number for a pointer to a text type", body: `{"pointer":5}`, field: "pointer", param: "string"},
		{name: "number for time", body: `{"created":5}`, field: "created", param: "string", nested: true},
		{name: "number for bytes", body: `{"image":5}`, field: "image", param: "string"},
		{name: "untagged field", body: `{"Untagged":true}`, field: "Untagged", param: "integer"},
		{name: "name in another case", body: `{"QUANTITY":"CANARY"}`, field: "quantity", param: "integer"},
		{name: "exact name wins", body: `{"TWIN":"CANARY"}`, field: "TWIN", param: "integer"},
		{name: "element field", body: `{"lines":[{},{"quantity":"CANARY"}]}`, field: "lines[1].quantity", param: "integer", nested: true},
		{name: "element", body: `{"lines":[7]}`, field: "lines[0]", param: "object", nested: true},
		{name: "nested arrays", body: `{"grid":[[1],[2,"CANARY"]]}`, field: "grid[1][1]", param: "integer", nested: true},
		{name: "pointers", body: `{"optional":[null,{"discount":300}]}`, field: "optional[1].discount", param: "integer", nested: true},
		{name: "path in another case", body: `{"LINES":[{"Quantity":""}]}`, field: "lines[0].quantity", param: "integer", nested: true},
		{name: "nested struct", body: `{"audit":{"source":false}}`, field: "audit.source", param: "string", nested: true},
		{name: "embedded struct", body: `{"source":[]}`, field: "source", param: "string", nested: true},
		{name: "embedded struct with a field of its name", body: `{"notes":5}`, field: "notes", param: "array", nested: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input typeRequest
			err := validation.DecodeJSON([]byte(tc.body), &input, validator.New())
			want := apperror.Violation{
				Field: tc.field,
				Rule:  apperror.RuleType,
				Param: tc.param,
			}
			identified := wholePath || !tc.nested
			if !identified {
				want = apperror.Violation{}
			}
			if violation, ok := validation.TypeViolation(&input, err); ok != identified || violation != want {
				t.Fatalf("violation = %#v, %v, want %#v; decoder: %v", violation, ok, want, err)
			}
		})
	}
}

func TestTypeViolationLeavesOtherErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "valid", body: `{"active":true}`},
		{name: "empty", body: " "},
		{name: "syntax", body: `{"active":1,}`},
		{name: "trailing data", body: `{"active":true} {"active":1}`},
		{name: "trailing number", body: `{"active":true} 1e999`},
		{name: "not an object", body: `[1e999]`},
		{name: "unknown field", body: `{"unknown":1}`},
		{name: "own decoder with a field of root", body: `{"window":{"quantity":"CANARY"}}`},
		{name: "own anonymous decoder with a field of root", body: `{"anonymous":{"quantity":"CANARY"}}`},
		{name: "map element", body: `{"counts":{"daily":"CANARY"}}`},
		{name: "map element with a number as key", body: `{"counts":{"1":"CANARY"}}`},
		{name: "field in a map element", body: `{"limits":{"daily":{"quantity":"CANARY"}}}`},
		{name: "interface", body: `{"extra":{"quantity":1e999}}`},
		{name: "interface with methods", body: `{"label":5}`},
		{name: "interface that decodes text", body: `{"text":5}`},
		{name: "name with a dot", body: `{"a.b":"CANARY"}`},
		{name: "number for a quoted integer", body: `{"quoted":5}`},
		{name: "date format", body: `{"created":"CANARY"}`},
		{name: "base64 format", body: `{"image":"!"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input typeRequest
			err := validation.DecodeJSON([]byte(tc.body), &input, validator.New())
			if violation, ok := validation.TypeViolation(&input, err); ok {
				t.Fatalf("violation = %#v; decoder: %v", violation, err)
			}
		})
	}
}

func TestTypeViolationNeedsNamedRoot(t *testing.T) {
	var input struct {
		Quantity int64 `json:"quantity"`
	}
	err := validation.DecodeJSON([]byte(`{"quantity":"1"}`), &input, validator.New())
	if violation, ok := validation.TypeViolation(&input, err); ok {
		t.Fatalf("violation = %#v; decoder: %v", violation, err)
	}
}

// Go 1.27 does not identify these fields, earlier versions do.
func TestTypeViolationIdentifiedBeforeGo127(t *testing.T) {
	for _, want := range []struct {
		body  string
		field string
		param string
	}{
		{body: `{"amount":true}`, field: "amount", param: "number"},
		{body: `{"Twin":"CANARY"}`, field: "twin", param: "integer"},
	} {
		var input typeRequest
		err := validation.DecodeJSON([]byte(want.body), &input, validator.New())
		violation, ok := validation.TypeViolation(&input, err)
		if ok == reportsWholePath() || ok && (violation.Field != want.field || violation.Param != want.param) {
			t.Errorf("%s: violation = %#v, %v; decoder: %v", want.body, violation, ok, err)
		}
	}
}

func TestTypeViolationMatchesRulePath(t *testing.T) {
	if !reportsWholePath() {
		t.Skip("encoding/json reports no element numbers before Go 1.27")
	}
	type line struct {
		Quantity int `json:"quantity" validate:"gt=0"`
	}
	type request struct {
		Groups [][]line `json:"groups" validate:"dive,dive"`
	}
	v := validator.New()
	v.RegisterTagNameFunc(validation.FieldNames("json"))

	const body = `{"groups":[[],[{"quantity":0}]]}`
	var input request
	var failures validator.ValidationErrors
	if err := validation.DecodeJSON([]byte(body), &input, v); !errors.As(err, &failures) {
		t.Fatalf("validation error = %v", err)
	}
	err := validation.DecodeJSON([]byte(strings.Replace(body, "0", `"1"`, 1)), &input, v)
	violation, ok := validation.TypeViolation(&input, err)
	if rule := validation.Violations(&input, failures)[0]; !ok || violation.Field != rule.Field {
		t.Fatalf("type path = %q, %v, rule path = %q", violation.Field, ok, rule.Field)
	}
}
