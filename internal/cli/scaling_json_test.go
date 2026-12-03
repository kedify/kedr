package cli

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/kedify/recommender/scaling"
)

func TestScalingReportKeepsLegacyActivationUnits(t *testing.T) {
	zero, seconds := 0, 42
	cooldown := scaling.Result{Setting: scaling.Cooldown, Proposed: &seconds}
	redis := scaling.Result{Setting: "redis-activation", Proposed: &zero}
	for _, findings := range [][]scaling.Result{nil, {cooldown}, {cooldown, redis}} {
		var b bytes.Buffer
		if err := writeScalingReport(&b, findings); err != nil {
			t.Fatal(err)
		}
		var row struct {
			Proposed *int
			Findings []scaling.Result
		}
		if err := json.Unmarshal(b.Bytes(), &row); err != nil || row.Findings == nil || len(row.Findings) != len(findings) {
			t.Fatal(b.String(), err)
		}
		if len(findings) == 2 {
			if row.Proposed == nil || *row.Proposed != 0 {
				t.Fatal(b.String())
			}
		} else if row.Proposed != nil {
			t.Fatal(b.String())
		}
	}
}
