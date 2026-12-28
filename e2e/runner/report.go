package runner

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/yuxincs/loom/e2e/internal/check"
)

const ReportFile = "scenarios.jsonl"

type Event struct {
	Target   string   `json:"target"`
	Scenario string   `json:"scenario"`
	Elapsed  *float64 `json:"elapsed"`
}

func record(root, target, id string, seconds *float64) {
	file := check.Must(os.OpenFile(filepath.Join(root, ReportFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600))
	defer file.Close()
	check.OK(json.NewEncoder(file).Encode(Event{target, id, seconds}))
}

type Report []Event

func (r *Report) Collect(reader io.Reader) error {
	decoder := json.NewDecoder(reader)
	for {
		var e Event
		if err := decoder.Decode(&e); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		*r = append(*r, e)
	}
}

// A missing end event indicates an interrupted or failed scenario.
func (r Report) Show(suite *Suite, targets []string) error {
	width := len("Scenario")
	for _, s := range suite.Scenarios {
		width = max(width, len(s.ID))
	}
	fmt.Printf("\n%-*s", width, "Scenario")
	for _, target := range targets {
		fmt.Printf(" %14s", target)
	}
	fmt.Println()
	missing := 0
	for _, s := range suite.Scenarios {
		fmt.Printf("%-*s", width, s.ID)
		for _, target := range targets {
			var times []*float64
			for _, e := range r {
				if e.Target == target && e.Scenario == s.ID {
					times = append(times, e.Elapsed)
				}
			}
			cell := "FAIL"
			if len(times) == 2 && times[0] == nil && times[1] != nil {
				cell = fmt.Sprintf("PASS %.2fs", *times[1])
			} else {
				missing++
				if len(times) == 0 {
					cell = "not run"
				}
			}
			fmt.Printf(" %14s", cell)
		}
		fmt.Println()
	}
	if missing > 0 {
		return fmt.Errorf("%d scenario results failed or missing", missing)
	}
	return nil
}
