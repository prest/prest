package formatters

import (
	"encoding/json"
	"fmt"
	"testing"
)

type str struct{}

func (s str) String() string {
	return "test"
}

func TestFormatArray(t *testing.T) {
	testCases := []struct {
		name string
		in   interface{}
		ret  string
	}{
		{"array string", []string{"value 1", "value 2", "value 3"}, `{"value 1","value 2","value 3"}`},
		{"array int", []int{10, 20, 30}, `{10,20,30}`},
		{"empty array", []int{}, `{}`},
		{"stringer array", []fmt.Stringer{str{}, str{}, str{}}, `{"test","test","test"}`},
		{"interface array", nil, `{"value 1","value 2","value 3"}`},
		{"nil", nil, ""},
		// JSON numbers decoded with UseNumber stay unquoted and exact
		{"json number array", []interface{}{json.Number("1"), json.Number("9007199254740993")}, `{1,9007199254740993}`},
		// numbers decoded without UseNumber arrive as float64
		{"float array", []interface{}{float64(1), 2.5}, `{1,2.5}`},
		{"mixed array", []interface{}{json.Number("3"), "x"}, `{3,"x"}`},
		// JSON booleans and nulls inside an array must not be dropped
		{"bool array", []interface{}{true, false}, `{true,false}`},
		{"bool after string", []interface{}{"a", true}, `{"a",true}`},
		{"null in array", []interface{}{"a", nil, "b"}, `{"a",NULL,"b"}`},
	}

	// define interface array
	values := make([]interface{}, 3)
	values[0] = "value 1"
	values[1] = "value 2"
	values[2] = "value 3"
	testCases[4].in = values

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ret := FormatArray(tc.in)
			if ret != tc.ret {
				t.Errorf("expected %v, but got %v", tc.ret, ret)
			}
		})
	}
}
