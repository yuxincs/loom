package regressions

import (
	"fmt"
	"image"
	"image/color"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/yuxincs/loom/e2e/fixtures"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

// Supply only layout detections. Verify independently at the provider that
// each request crops actual source pixels and uses the expected prompt.
func recognition(lib *runner.Library) {
	models := fixtures.Start()
	defer models.Close()
	app := runner.Configured(filepath.Join(lib.Root, "recognition"), lib.Runtime.URL, map[string]string{
		"LOOM_OCR_URL": models.URL, "LOOM_OCR_MODEL": "fixture-unavailable",
		"LOOM_OCR_API_KEY": fixtures.ProviderKey("ocr"), "LOOM_OCR_CONCURRENCY": "4",
	})
	defer app.Stop()
	defer lib.Fixtures(nil)
	// A live model change keeps this role's private endpoint and key.
	saveSettings(app, Object{"ocr": "fixture-ocr"})
	db := app.DB()
	defer db.Close()

	page := image.NewRGBA(image.Rect(0, 0, 240, 320))
	for y := range 320 {
		width := 180
		if y >= 160 {
			width = 220
		}
		for x := range 240 {
			v := uint8(255)
			if x >= 20 && x < width && y%160 >= 24 && y%160 < 136 && y%12 < 4 {
				v = 0
			}
			page.SetRGBA(x, y, color.RGBA{v, v, v, 255})
		}
	}
	verify := func(layout Object, expected string, calls ...fixtures.Attempt) {
		doc := fixtures.Document{Name: "regions.png", Bytes: fixtures.PNG(page)}
		lib.Fixtures(Object{doc.Key(): Object{"pages": 1, "markdown": "", "recognition": layout}})
		models.OCR.Expect(page, calls)
		id := app.Upload(doc)
		// Rejection can be terminal or retryable. Observe the first durable
		// outcome, then delete the disposable job.
		runner.Until("first OCR attempt", func() bool {
			return runner.Scalar[bool](db, `SELECT status<>'processing' OR EXISTS (
              SELECT 1 FROM ingest_jobs WHERE document_id=? AND attempts>0)
              FROM documents WHERE id=?`, id, id)
		})
		check.Run(fmt.Sprintf("OCR script for %s", check.JSON(layout)), models.OCR.Verify)
		detail := app.JSON(fmt.Sprintf("/documents/%d", id))
		ranges := []Object{}
		if expected != "" {
			check.Expect(detail["status"], "ready", "recognized document")
			ranges = append(ranges, Object{"page": 1, "start": 0, "end": utf8.RuneCountInString(expected)})
			app.Wait(1, 10)
		} else {
			check.That(detail["status"] != "ready", "published incomplete OCR")
		}
		check.Expect(detail["content"], expected, "assembled OCR")
		check.Expect(detail["page_ranges"], ranges, "OCR boundaries")
		app.Delete(id)
	}

	const text = "Text Recognition:"
	const otsl = "<otsl><fcel>Item<fcel>Qty<nl><fcel>Pencil<fcel>3<nl></otsl>"
	const markdown = "| Item | Qty |\n| --- | --- |\n| Pencil | 3 |"
	full := [4]int{0, 0, 240, 320}
	region := func(kind string, bounds [4]int) Object { return Object{"kind": kind, "bbox": bounds} }
	call := func(prompt string, bounds [4]int, output *string) fixtures.Attempt {
		return fixtures.Attempt{Prompt: prompt, Bounds: bounds, Output: output}
	}
	table := Object{"regions": []Object{region("table", full)}}
	tableCall := func(output *string) fixtures.Attempt { return call("Table Recognition:", full, output) }
	verify(table, markdown, tableCall(new(otsl)))
	verify(table, "<table>\n<tr><td colspan=\"2\" rowspan=\"2\">A &amp; &lt;B&gt;</td><td>Qty</td></tr>\n<tr><td>3</td></tr>\n</table>",
		tableCall(new("<otsl><fcel>A & <B><lcel><fcel>Qty<nl><ucel><xcel><fcel>3<nl></otsl>")))
	verify(table, "A B", tableCall(new("<otsl><fcel>A<lcel><nl><ucel><fcel>B</otsl>")), call(text, full, new("A B")))
	verify(table, "Pencil 3", tableCall(nil), call(text, full, new("Pencil 3")))
	verify(Object{"regions": []Object{region("chart", full)}}, markdown, call("Chart to Table:", full, new(otsl)))

	// A detector miss uses the whole sheet. The two retry strips must
	// both succeed before any text may be published.
	fallback := Object{"regions": []Object{}}
	for _, last := range []string{"Total 3", ""} {
		expected := ""
		if last != "" {
			expected = "Café 💡\n\n" + last
		}
		verify(fallback, expected, call(text, full, nil),
			call(text, [4]int{0, 0, 240, 160}, new("Café 💡")), call(text, [4]int{0, 160, 240, 320}, &last))
	}

	// Reverse the detections and supply a cycle in the successor graph.
	// A two-request barrier verifies actual concurrent transcription.
	heading, line := [4]int{0, 0, 240, 64}, [4]int{10, 70, 238, 132}
	formula, seal := [4]int{20, 144, 224, 220}, [4]int{30, 230, 195, 310}
	order := Object{
		"queries":   []int{1, 6, 8, 9},
		"relative":  [][3]float32{{9, 1, 3}, {9, 6, 3}, {9, 8, 3}},
		"successor": [][3]float32{{8, 6, 0.9}, {6, 1, 0.8}, {1, 8, 0.2}},
	}
	mixed := Object{"order": order, "regions": []Object{
		region("seal", seal), region("formula", formula), region("text", line), region("heading", heading),
	}}
	a, b := call(text, heading, new("Parts list")), call(text, line, new("Café 💡"))
	a.Barrier = fixtures.NewBarrier(2)
	b.Barrier = a.Barrier
	verify(mixed, "# Parts list\n\nCafé 💡\n\n$$x+1$$\n\nApproved", a, b,
		call("Formula Recognition:", formula, new("$$x+1$$")), call("Seal Recognition:", seal, new("Approved")))

	first, second := [4]int{20, 184, 220, 296}, [4]int{20, 24, 180, 136}
	regions := Object{"regions": []Object{region("ignore", [4]int{0, 0, 240, 20}), region("text", first), region("text", second)}}
	verify(regions, "First\n\nSecond", call(text, first, new("First")), call(text, second, new("Second")))
	verify(regions, "", call(text, first, new("First")), call(text, second, new("")))

	// A vertical rule prevents splitting. Context exhaustion permits one
	// longer request. Frequency penalties apply only to looping output.
	for y := range 320 {
		page.SetRGBA(12, y, color.RGBA{A: 255})
	}
	repeated := strings.TrimSpace(strings.Repeat("Repeated text from a synthetic form\n", 20))
	for _, test := range []struct {
		loop     bool
		output   *string
		expected string
	}{
		{false, new("Complete ledger"), "Complete ledger"},
		{true, new("Only one row"), "Only one row"},
		{false, new("  "), ""}, {true, nil, ""}, {true, &repeated, ""},
	} {
		partial := "partial heading"
		if test.loop {
			partial = strings.Repeat("stuck row\n", 200)
		}
		start, retry := call(text, full, &partial), call(text, full, test.output)
		start.Truncated, retry.Extended, retry.Looping = true, true, test.loop
		verify(fallback, test.expected, start, retry)
	}
	verify(fallback, repeated, call(text, full, &repeated))
	verify(fallback, "", call(text, full, nil))
	ambiguous := call(text, full, new("private-ocr-choice"))
	ambiguous.Ambiguous = true
	verify(fallback, "", ambiguous)
	check.That(!strings.Contains(app.Log(), "private-ocr-choice"), "OCR choice leaked in diagnostics")
	reset := saveSettings(app, Object{})
	check.Expect(check.Obj(reset["effective"])["ocr"], "fixture-unavailable", "reset OCR model")
	app.Audit()
	fmt.Println("ok   per-region OCR, reading order, cropped PNGs, text and table recovery, incomplete page rejection")
}
