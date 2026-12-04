package essentialed

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// progressReport is shaped as the documentation describes, with GED Academy
// (5), HiSET Academy (7) and the disputed numbers 38 and 39.
const progressReport = `{"records":[
 {"product":{"id":5,"name":"GED Academy"},"courses":[
   {"id":1,"name":"Math Reasoning","levels":[{"id":1,"name":"Level 1","pctcomplete":100},{"id":2,"name":"Level 2","pctcomplete":50}]},
   {"id":2,"name":"RLA Reading","levels":[{"id":1,"name":"Level 1","pctcomplete":null},{"id":2,"name":"Level 2","pctcomplete":100}]}]},
 {"product":{"id":7,"name":"HiSET Academy"},"courses":[
   {"id":1,"name":"Mathematics","levels":[{"id":1,"name":"Level 1","pctcomplete":100}]}]},
 {"product":{"id":38,"name":"Disputed 38"},"courses":[{"id":1,"levels":[{"id":1,"pctcomplete":10}]}]},
 {"product":{"id":39,"name":"Disputed 39"},"courses":[{"id":1,"levels":[{"id":1,"pctcomplete":20}]}]}
],"at_end":true}`

func TestProgress(t *testing.T) {
	report := progressReport
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v20181129/users/4242/progress" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, report)
	})
	a := NewAdapter(c)
	if !providers.Supports(a, providers.OpReadProgress) {
		t.Fatal("ReadProgress not advertised")
	}
	got, err := a.ReadProgress(context.Background(), providers.LearningRecordQuery{StudentID: "4242", CourseID: "GED_ACADEMY"})
	if err != nil || !got.Available || got.Completed == nil || got.Total == nil || got.Percent == nil {
		t.Fatalf("%+v %v", got, err)
	}
	if *got.Completed != 2 || *got.Total != 4 || *got.Percent != 62.5 {
		t.Fatalf("progress %d of %d, %.1f%%; want 2 of 4, 62.5%%", *got.Completed, *got.Total, *got.Percent)
	}

	// Products whose number is unknown or disputed show nothing.
	for _, product := range []string{"TABE1314_PRACTICE_ACADEMY", "TABE_1314_ACADEMY", "MINDPLAY"} {
		if got, err := c.Progress(context.Background(), "4242", product); err != nil || got.Available {
			t.Fatalf("%s: %+v %v", product, got, err)
		}
	}
	if got, err := c.Progress(context.Background(), "4242", "WORK_ESSENTIALS"); err != nil || got.Available {
		t.Fatalf("%+v %v", got, err)
	}
	for _, bad := range [][2]string{{"x", "GED_ACADEMY"}, {"4242", "ged academy"}} {
		if _, err := c.Progress(context.Background(), bad[0], bad[1]); err == nil {
			t.Fatalf("%v accepted", bad)
		}
	}
	if _, err := c.Progress(context.Background(), "99", "GED_ACADEMY"); err == nil {
		t.Fatal("an unknown student's progress was accepted")
	}
	report = `{"records":[{"product":{"id":5},"courses":[{"id":1,"levels":[{"id":1,"pctcomplete":140}]}]}],"at_end":true}`
	if _, err := c.Progress(context.Background(), "4242", "GED_ACADEMY"); err == nil {
		t.Fatal("a percentage over 100 was accepted")
	}
}
