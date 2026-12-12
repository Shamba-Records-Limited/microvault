package recordpin

import (
	"errors"
	"strings"
	"testing"

	"github.com/samber/oops"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

func TestNewRecord_HashesTheCanonicalBytes(t *testing.T) {
	r := NewRecord([]byte(`{"a":1}`), "loan")
	const expected = "015abd7f5cc57a2dd94b7590f04ad8084273905ee33ec5cebeae62276a97f862"
	if r.SHA256 != expected || r.Tag != "loan" {
		t.Errorf("got %s %q", r.SHA256, r.Tag)
	}
	if err := r.Validate(); err != nil {
		t.Errorf("valid record rejected: %v", err)
	}
}

func TestRecord_Validate(t *testing.T) {
	good := NewRecord([]byte("x"), "tag")
	cases := map[string]Record{
		"short hash": {SHA256: "abc", Tag: "tag"},
		"upper hash": {SHA256: strings.ToUpper(good.SHA256), Tag: "tag"},
		"no tag":     {SHA256: good.SHA256, Tag: " "},
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			var oe oops.OopsError
			if err := r.Validate(); !errors.As(err, &oe) || oe.Code() != pkgErrors.CodeInvalidRecord {
				t.Errorf("err = %v, want invalid_record", err)
			}
		})
	}
}
