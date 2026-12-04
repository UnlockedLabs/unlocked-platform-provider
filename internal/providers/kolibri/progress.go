package kolibri

import (
	"context"
	"errors"
	"slices"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

const kolibriCompleted = "Completed"

type classSummary struct {
	ID         string        `json:"id"`
	FacilityID string        `json:"facility_id"`
	Learners   []summaryUser `json:"learners"`
	Groups     []group       `json:"groups"`
	Adhoc      []group       `json:"adhoclearners"`
	Lessons    []struct {
		Active      bool     `json:"active"`
		Assignments []string `json:"assignments"`
		NodeIDs     []string `json:"node_ids"`
	} `json:"lessons"`
	Exams []struct {
		// A draft quiz has a numeric ID and no active or archive flag.
		ID          any      `json:"id"`
		Active      bool     `json:"active"`
		Archive     bool     `json:"archive"`
		Assignments []string `json:"assignments"`
	} `json:"exams"`
	Content []struct {
		NodeID    string `json:"node_id"`
		ContentID string `json:"content_id"`
		Available bool   `json:"available"`
	} `json:"content"`
	ContentStatus []struct {
		LearnerID string `json:"learner_id"`
		ContentID string `json:"content_id"`
		Status    string `json:"status"`
	} `json:"content_learner_status"`
	ExamStatus []struct {
		LearnerID string `json:"learner_id"`
		ExamID    string `json:"exam_id"`
		Status    string `json:"status"`
	} `json:"exam_learner_status"`
}

type summaryUser struct {
	ID string `json:"id"`
}

type group struct {
	ID        string   `json:"id"`
	MemberIDs []string `json:"member_ids"`
}

// Progress counts what the class asks of user, as Canvas counts requirements:
// each resource in active lessons assigned to them, done when Kolibri marks it
// Completed, and each opened quiz assigned to them, done when submitted. The
// coach class summary reports it all in one request.
func (c *Client) Progress(ctx context.Context, class, user string) (providers.LearningProgress, error) {
	if !kolibriID.MatchString(class) || !kolibriID.MatchString(user) {
		return providers.LearningProgress{}, errors.New("invalid progress identity")
	}
	var s classSummary
	found, err := c.getJSON(ctx, "/coach/api/classsummary/"+class+"/", &s)
	if err != nil {
		return providers.LearningProgress{}, err
	}
	if !found || s.ID != class || s.FacilityID != c.facility {
		return providers.LearningProgress{}, errors.New("The class isn't in this Kolibri facility")
	}
	completed, total := s.progress(user)
	if total == 0 {
		return providers.LearningProgress{}, nil
	}
	return providers.LearningProgress{Available: true, Completed: &completed, Total: &total}, nil
}

func (s classSummary) progress(user string) (completed, total int) {
	if !slices.ContainsFunc(s.Learners, func(l summaryUser) bool { return l.ID == user }) {
		return 0, 0
	}
	// The collections that can assign work to user: the class, its learner
	// groups they belong to, and their individual-assignment group.
	mine := map[string]bool{s.ID: true}
	for _, g := range append(slices.Clone(s.Groups), s.Adhoc...) {
		if slices.Contains(g.MemberIDs, user) {
			mine[g.ID] = true
		}
	}
	assigned := func(to []string) bool {
		return slices.ContainsFunc(to, func(id string) bool { return mine[id] })
	}
	contentOf := map[string]string{}
	for _, n := range s.Content {
		if n.Available {
			contentOf[n.NodeID] = n.ContentID
		}
	}
	// Resources count once by content even when several lessons use them.
	resources := map[string]bool{}
	for _, l := range s.Lessons {
		if !l.Active || !assigned(l.Assignments) {
			continue
		}
		for _, node := range l.NodeIDs {
			if content, ok := contentOf[node]; ok {
				resources[content] = false
			}
		}
	}
	for _, st := range s.ContentStatus {
		if _, ok := resources[st.ContentID]; ok && st.LearnerID == user && st.Status == kolibriCompleted {
			resources[st.ContentID] = true
		}
	}
	quizzes := map[string]bool{}
	for _, e := range s.Exams {
		id, ok := e.ID.(string)
		if !ok || (!e.Active && !e.Archive) || !assigned(e.Assignments) {
			continue
		}
		quizzes[id] = false
	}
	for _, st := range s.ExamStatus {
		if _, ok := quizzes[st.ExamID]; ok && st.LearnerID == user && st.Status == kolibriCompleted {
			quizzes[st.ExamID] = true
		}
	}
	for _, done := range resources {
		total++
		if done {
			completed++
		}
	}
	for _, done := range quizzes {
		total++
		if done {
			completed++
		}
	}
	return completed, total
}
