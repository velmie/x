//go:build go1.27 && goexperiment.jsonv2

package validation_test

import (
	"fmt"

	"github.com/go-playground/validator/v10"

	"github.com/velmie/x/svc/validation"
)

func ExampleTypeViolation() {
	type line struct {
		Quantity int `json:"quantity" validate:"gte=1"`
	}
	type order struct {
		Lines []line `json:"lines" validate:"required,dive"`
	}
	data := []byte(`{"lines":[{"quantity":"2"}]}`)

	var input order
	err := validation.DecodeJSON(data, &input, validator.New())
	if violation, ok := validation.TypeViolation(&input, err); ok {
		fmt.Println(violation.Field, violation.Rule, violation.Param)
	}
	// Output: lines[0].quantity type integer
}
