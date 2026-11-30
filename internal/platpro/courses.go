package platpro

import (
	"context"
	"sort"
	"strings"
	"time"

	"unlocked-platform-provider/internal/providers"
)

type reportCourse struct {
	ProviderID uint   `json:"provider_id"`
	ID         string `json:"id"`
	Name       string `json:"name"`
}

// courseNames fills in course names from each platform's live catalog,
// adding catalog courses not already in saved. Course IDs stay the stable
// keys; nothing about enrollment is read or changed. A platform whose catalog
// can't be read keeps the names already in saved. The catalog is read as it
// is for approval at facility f, so a platform with organizational units
// (Essential Education's schools) lists that facility's own courses.
func (s *server) courseNames(ctx context.Context, f uint, platforms []platform, saved []reportCourse) []reportCourse {
	courses := append([]reportCourse{}, saved...)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	positions := map[uint]map[string]int{}
	for i, c := range courses {
		if positions[c.ProviderID] == nil {
			positions[c.ProviderID] = map[string]int{}
		}
		positions[c.ProviderID][c.ID] = i
	}
	for _, p := range platforms {
		conn, e := s.connector(p, providers.OpListCourses)
		if e != nil {
			continue
		}
		options, e := s.facilityOptions(ctx, p, conn, f)
		if e != nil {
			continue
		}
		catalog, e := conn.ListCourses(ctx, providers.CourseQuery{Options: options})
		if e != nil {
			continue
		}
		if positions[p.ID] == nil {
			positions[p.ID] = map[string]int{}
		}
		for _, c := range catalog {
			name := strings.TrimSpace(c.Name)
			if c.ID == "" || name == "" {
				continue
			}
			if i, ok := positions[p.ID][c.ID]; ok {
				courses[i].Name = name
			} else {
				positions[p.ID][c.ID] = len(courses)
				courses = append(courses, reportCourse{ProviderID: p.ID, ID: c.ID, Name: name})
			}
		}
	}
	sort.SliceStable(courses, func(i, j int) bool {
		if courses[i].ProviderID != courses[j].ProviderID {
			return courses[i].ProviderID < courses[j].ProviderID
		}
		if courses[i].Name != courses[j].Name {
			return courses[i].Name < courses[j].Name
		}
		return courses[i].ID < courses[j].ID
	})
	return courses
}
