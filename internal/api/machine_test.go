package api

import (
	"encoding/json"
	"testing"
)

func TestBudgetJSON(t *testing.T) {
	for _, tc := range []struct {
		value any
		want  string
	}{
		{Budget{Jobs: 2}, `{"jobs":2}`},
		{Budget{}, `{}`},
		{BudgetRequest{BudgetUpdate: BudgetUpdate{Jobs: new(0)}}, `{"jobs":0}`},
		{Budget{}.Report(), `{"jobs":0}`},
	} {
		got, err := json.Marshal(tc.value)
		if err != nil || string(got) != tc.want {
			t.Errorf("%+v marshaled as %s, %v; want %s", tc.value, got, err, tc.want)
		}
	}
}
