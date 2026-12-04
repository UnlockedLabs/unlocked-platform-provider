package kolibri

import (
	"context"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

const (
	groupMine  = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	groupOther = "a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2"
	adhocMine  = "a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3"
)

// summary is class1's coach summary shaped as Kolibri 0.19.5 returns it.
func summary(me, other string) map[string]any {
	lesson := func(active bool, to string, nodes ...string) map[string]any {
		return map[string]any{"id": "l-" + to, "active": active, "assignments": []string{to}, "node_ids": nodes, "resources": []any{}}
	}
	node := func(id, content string, available bool) map[string]any {
		return map[string]any{"node_id": id, "content_id": content, "available": available, "kind": "video"}
	}
	status := func(learner, content, st string) map[string]any {
		return map[string]any{"learner_id": learner, "content_id": content, "status": st}
	}
	exam := func(id any, active, archive bool, to string) map[string]any {
		return map[string]any{"id": id, "active": active, "archive": archive, "assignments": []string{to}}
	}
	return map[string]any{
		"id": class1, "facility_id": facility, "name": "GED Math",
		"learners":      []any{map[string]any{"id": me}, map[string]any{"id": other}},
		"groups":        []any{map[string]any{"id": groupMine, "member_ids": []string{me}}, map[string]any{"id": groupOther, "member_ids": []string{other}}},
		"adhoclearners": []any{map[string]any{"id": adhocMine, "member_ids": []string{me}}},
		"lessons": []any{
			lesson(true, class1, "n1", "n2"),    // whole class
			lesson(true, groupMine, "n3", "n4"), // my group; n3 is n2's content again
			lesson(false, class1, "n5"),         // not active
			lesson(true, groupOther, "n6"),      // another group
			lesson(true, adhocMine, "n7", "n8"), // me alone; n7 isn't on this device
		},
		"content": []any{node("n1", "c1", true), node("n2", "c2", true), node("n3", "c2", true), node("n4", "c4", true),
			node("n5", "c5", true), node("n6", "c6", true), node("n7", "c7", false), node("n8", "c8", true)},
		"content_learner_status": []any{status(me, "c1", "Completed"), status(me, "c2", "Completed"), status(me, "c4", "Started"),
			status(other, "c8", "Completed"), status(me, "c6", "Completed"), status(me, "c5", "Completed")},
		"exams": []any{
			exam("e1", true, false, class1),    // open
			exam("e2", false, true, adhocMine), // closed
			exam("e3", false, false, class1),   // not opened yet
			exam(7, false, false, class1),      // draft
		},
		"exam_learner_status": []any{
			map[string]any{"learner_id": me, "exam_id": "e2", "status": "Completed"},
			map[string]any{"learner_id": me, "exam_id": "e1", "status": "Started"},
			map[string]any{"learner_id": other, "exam_id": "e1", "status": "Completed"},
			map[string]any{"learner_id": me, "exam_id": "e3", "status": "Completed"},
		},
	}
}

func TestProgress(t *testing.T) {
	f, c := setup(t)
	me := f.add(&fakeUser{Username: "ue2"}).ID
	other := f.add(&fakeUser{Username: "ue5"}).ID
	f.summaries = map[string]map[string]any{class1: summary(me, other)}
	a := NewAdapter(c)
	if !providers.Supports(a, providers.OpReadProgress) {
		t.Fatal("ReadProgress not advertised")
	}
	got, err := a.ReadProgress(context.Background(), providers.LearningRecordQuery{StudentID: me, CourseID: class1})
	if err != nil || !got.Available || got.Completed == nil || got.Total == nil {
		t.Fatalf("%+v %v", got, err)
	}
	// Assigned: c1, c2, c4, c8 and quizzes e1, e2. Done: c1, c2, e2.
	if *got.Completed != 3 || *got.Total != 6 {
		t.Fatalf("progress %d of %d, want 3 of 6", *got.Completed, *got.Total)
	}

	stranger := f.add(&fakeUser{Username: "ue9"}).ID
	if got, err := c.Progress(context.Background(), class1, stranger); err != nil || got.Available {
		t.Fatalf("%+v %v", got, err)
	}
	empty := summary(me, other)
	empty["lessons"], empty["exams"] = []any{}, []any{}
	f.summaries[class1] = empty
	if got, err := c.Progress(context.Background(), class1, me); err != nil || got.Available {
		t.Fatalf("%+v %v", got, err)
	}
	// Another facility's class, a missing class and bad IDs are refused.
	elsewhere := summary(me, other)
	elsewhere["facility_id"] = other
	f.summaries[class1] = elsewhere
	if _, err := c.Progress(context.Background(), class1, me); err == nil {
		t.Fatal("another facility's class was read")
	}
	if _, err := c.Progress(context.Background(), "c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2", me); err == nil {
		t.Fatal("a missing class summary was accepted")
	}
	if _, err := c.Progress(context.Background(), "../x", me); err == nil {
		t.Fatal("invalid class accepted")
	}
}
