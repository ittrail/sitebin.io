package mediatype

import (
	"errors"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	mt, params, err := Parse(`form-data; name="file"; filename="assets/app.js"`)
	if err != nil || mt != "form-data" || params["filename"] != "assets/app.js" {
		t.Errorf("Parse = %q, %v, %v", mt, params, err)
	}
	long := `form-data; name="file"; filename="` + strings.Repeat("a", MaxBytes) + `"`
	if _, params, err := Parse(long); !errors.Is(err, ErrTooLong) || params != nil {
		t.Errorf("a value past the limit = %v, %v; want ErrTooLong", params, err)
	}
}
