// SPDX-License-Identifier: MIT

package serve

import (
	"encoding/json"
	"testing"
)

func TestRequest_ResponseFormatSetsNeedsJSON(t *testing.T) {
	cases := map[string]bool{
		`{}`:                                  false,
		`{"response_format":{"type":"text"}}`: false,
		`{"response_format":{"type":"json_object"}}`:                            true,
		`{"response_format":{"type":"json_schema","json_schema":{"name":"x"}}}`: true,
	}
	for body, want := range cases {
		var in chatRequest
		if err := json.Unmarshal([]byte(body), &in); err != nil {
			t.Fatal(err)
		}
		if got := request(in, Request{}, nil).NeedsJSON; got != want {
			t.Errorf("%s: NeedsJSON = %v, want %v", body, got, want)
		}
	}
}
