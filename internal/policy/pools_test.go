package policy

import (
	"reflect"
	"testing"
)

func TestNormalizePools(t *testing.T) {
	got, err := NormalizePools([]string{"dev", "dev", "Dev", "x_1-y"})
	if err != nil || !reflect.DeepEqual(got, []string{"dev", "Dev", "x_1-y"}) {
		t.Fatal(got, err)
	}
	for _, name := range []string{"", " dev", "dev ", "-dev", "开发"} {
		if _, err := NormalizePools([]string{name}); err == nil {
			t.Fatal(name)
		}
	}
}
