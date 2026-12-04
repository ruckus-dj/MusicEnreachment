package jobs

import (
	"reflect"
	"testing"
)

func periodicJobField(t *testing.T, value reflect.Value, names ...string) reflect.Value {
	t.Helper()
	for _, name := range names {
		for value.Kind() == reflect.Pointer || value.Kind() == reflect.Interface {
			value = value.Elem()
		}
		if value.Kind() != reflect.Struct {
			t.Fatalf("inspect periodic job field %s: kind %s is not a struct", name, value.Kind())
		}
		value = value.FieldByName(name)
		if !value.IsValid() {
			t.Fatalf("inspect periodic job field %s: field is absent", name)
		}
	}
	return value
}
