package validation_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/gorilla/schema"

	"github.com/velmie/x/svc/validation"
)

func TestDecodeQueryLiteralName(t *testing.T) {
	type input struct {
		Price int `json:"price" queryname:"filter[price.min]"`
	}
	for _, raw := range []string{"filter[price.min]=7", "filter%5Bprice.min%5D=7"} {
		var dst input
		if err := validation.DecodeQuery(raw, &dst, newQueryValidator()); err != nil || dst.Price != 7 {
			t.Fatalf("%s: value=%v error=%v", raw, dst, err)
		}
	}
	for _, raw := range []string{"price=7", "Price=7", "filter[PRICE.min]=7", "filter.price.min=7", "filter[price.max]=7", "input.price=7"} {
		var dst input
		if err := validation.DecodeQuery(raw, &dst, newQueryValidator()); err == nil || !strings.Contains(err.Error(), "unknown query parameter") {
			t.Fatalf("%s: error=%v", raw, err)
		}
	}
	var dst input
	err := validation.DecodeQuery("filter[price.min]=bad", &dst, newQueryValidator())
	var failure *validation.QueryError
	var native schema.MultiError
	if !errors.As(err, &failure) || failure.Field != "filter[price.min]" || failure.Param != "integer" || !errors.As(err, &native) {
		t.Fatalf("binding diagnostic=%v", err)
	}
}

func TestDecodeQueryFirst(t *testing.T) {
	for _, test := range []struct {
		raw  string
		want int
	}{
		{
			raw:  "count=2&COUNT=3",
			want: 2,
		},
		{
			raw:  "count=&count=3",
			want: 9,
		},
		{
			raw:  "count=2&count=",
			want: 2,
		},
		{
			raw:  "count=2&count=invalid",
			want: 2,
		},
		{
			raw:  "",
			want: 9,
		},
	} {
		dst := struct {
			Count int `json:"count" query:"first"`
		}{
			Count: 9,
		}
		if err := validation.DecodeQuery(test.raw, &dst, newQueryValidator()); err != nil || dst.Count != test.want {
			t.Fatalf("%s: value=%v want=%d error=%v", test.raw, dst, test.want, err)
		}
	}
	var dst struct {
		Count int `queryname:"page[size]" query:"single"`
	}
	if err := validation.DecodeQuery("page[size]=4", &dst, newQueryValidator()); err != nil || dst.Count != 4 {
		t.Fatalf("Go binding key: value=%v error=%v", dst, err)
	}
	err := validation.DecodeQuery("page[size]=&page[size]=2", &dst, newQueryValidator())
	var failure *validation.QueryError
	if !errors.As(err, &failure) || failure.Field != "page[size]" || failure.Rule != "max" || failure.Param != "1" {
		t.Fatalf("count diagnostic=%v", err)
	}
}

func TestDecodeQueryLiteralEmbedded(t *testing.T) {
	type QueryPrice struct {
		Price int `json:"price" queryname:"filter[price.min]" query:"first"`
	}
	var dst struct {
		QueryPrice
	}
	if err := validation.DecodeQuery("filter[price.min]=7&filter[price.min]=8", &dst, newQueryValidator()); err != nil || dst.Price != 7 {
		t.Fatalf("value=%v error=%v", dst, err)
	}
}

func TestDecodeQueryLiteralMetadata(t *testing.T) {
	type QueryPrice struct {
		Price int `json:"price" queryname:"filter[price.min]"`
	}
	for _, dst := range []any{
		&struct {
			First  int `json:"same" queryname:"first"`
			Second int `json:"SAME" queryname:"second"`
		}{},
		&struct {
			First  int `json:"first" queryname:"same"`
			Second int `json:"second" queryname:"same"`
		}{},
		&struct {
			First  int `json:"first" queryname:"COUNT"`
			Second int `json:"count"`
		}{},
		&struct {
			QueryPrice
			Other int `json:"PRICE" queryname:"other"`
		}{},
		&struct {
			QueryPrice `queryname:"filter"`
		}{},
		&struct {
			Value []int `query:"first"`
		}{},
		&struct {
			Value int `queryname:""`
		}{},
	} {
		if err := validation.DecodeQuery("", dst, newQueryValidator()); err == nil {
			t.Fatalf("accepted invalid metadata %T", dst)
		}
	}
}

func TestDecodeQueryFirstScalarTypes(t *testing.T) {
	initial := int64(9)
	dst := struct {
		Count *int64    `json:"count" query:"first"`
		Text  queryText `json:"decoded" query:"first"`
		Names string    `json:"names" queryname:"filter[names]" query:"first"`
	}{
		Count: &initial,
	}
	err := validation.DecodeQuery("count=&count=2&decoded=&decoded=ignored&filter[names]=a,b&filter[names]=c", &dst, newQueryValidator())
	if err != nil || dst.Count != &initial || dst.Text != "decoded:" || dst.Names != "a,b" {
		t.Fatalf("value=%+v error=%v", dst, err)
	}
	err = validation.DecodeQuery("count=invalid&count=2", &dst, newQueryValidator())
	var failure *validation.QueryError
	if !errors.As(err, &failure) || failure.Field != "count" || failure.Cause == nil {
		t.Fatalf("first failure=%v", err)
	}
}

func TestDecodeQueryDistinctLiteralCase(t *testing.T) {
	var dst struct {
		Lower int `json:"lower" queryname:"filter[count]"`
		Upper int `json:"upper" queryname:"FILTER[count]"`
	}
	err := validation.DecodeQuery("filter[count]=2&FILTER[count]=3", &dst, newQueryValidator())
	if err != nil || dst.Lower != 2 || dst.Upper != 3 {
		t.Fatalf("value=%+v error=%v", dst, err)
	}
}
