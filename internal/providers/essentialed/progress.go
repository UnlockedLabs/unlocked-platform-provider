package essentialed

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// productNumbers maps API identifiers to the numbers the progress report uses,
// where two versions of Appendix A agree. TABE_1314_ACADEMY (38 or 39) and
// GED_PRACTICE_ACADEMY_SPANISH (39) conflict, and TABE1314_PRACTICE_ACADEMY
// and CASAS_GOALS_PRACTICE_ACADEMY appear in neither, so they show no
// progress rather than another product's. The report doesn't cover MindPlay.
var productNumbers = map[string]int{
	"GED_ACADEMY":                    5,
	"HISET_ACADEMY":                  7,
	"COMPUTER_ESSENTIALS":            10,
	"WORK_ESSENTIALS":                17,
	"MONEY_ESSENTIALS":               18,
	"COLLEGE_ESSENTIALS":             20,
	"DREAM_CATCHER":                  26,
	"TABE_1112_ACADEMY":              27,
	"ABE_VIRTUAL_TUTOR":              28,
	"CASAS_GOALS_ACADEMY":            29,
	"GED_PRACTICE_ACADEMY":           33,
	"HISET_PRACTICE_ACADEMY":         34,
	"GED_ACADEMY_SPANISH":            35,
	"HISET_ACADEMY_SPANISH":          36,
	"HISET_PRACTICE_ACADEMY_SPANISH": 40,
}

type progressLevel struct {
	ID          json.Number `json:"id"`
	PctComplete *float64    `json:"pctcomplete"`
}

type progressRecord struct {
	Product struct {
		ID json.Number `json:"id"`
	} `json:"product"`
	Courses []struct {
		ID     json.Number     `json:"id"`
		Levels []progressLevel `json:"levels"`
	} `json:"courses"`
	// The documentation lists levels under courses but describes them as the
	// product's, so levels directly on the record count too.
	Levels []progressLevel `json:"levels"`
}

// Progress counts levels, the only thing GET users/{id}/progress reports:
// Completed is levels at 100%, Total all the product's levels, and Percent
// their average, an unstarted (null) level counting as 0.
func (c *Client) Progress(ctx context.Context, student, product string) (providers.LearningProgress, error) {
	if !positiveID.MatchString(student) || !productID.MatchString(product) {
		return providers.LearningProgress{}, errors.New("invalid progress identity")
	}
	number, known := productNumbers[product]
	if !known {
		return providers.LearningProgress{}, nil
	}
	list, err := c.records(ctx, "/users/"+student+"/progress", url.Values{})
	if err != nil {
		return providers.LearningProgress{}, err
	}
	levels := map[string]float64{}
	for _, raw := range list {
		var r progressRecord
		if json.Unmarshal(raw, &r) != nil {
			return providers.LearningProgress{}, errors.New("invalid Essential Education progress")
		}
		if r.Product.ID.String() != strconv.Itoa(number) {
			continue
		}
		add := func(course string, l progressLevel) error {
			pct := 0.0
			if l.PctComplete != nil {
				pct = *l.PctComplete
			}
			if !positiveID.MatchString(l.ID.String()) || pct < 0 || pct > 100 {
				return errors.New("invalid Essential Education progress")
			}
			levels[course+"/"+l.ID.String()] = pct
			return nil
		}
		for _, course := range r.Courses {
			for _, l := range course.Levels {
				if err := add(course.ID.String(), l); err != nil {
					return providers.LearningProgress{}, err
				}
			}
		}
		for _, l := range r.Levels {
			if err := add("", l); err != nil {
				return providers.LearningProgress{}, err
			}
		}
	}
	if len(levels) == 0 {
		return providers.LearningProgress{}, nil
	}
	completed, total, sum := 0, len(levels), 0.0
	for _, pct := range levels {
		sum += pct
		if pct >= 100 {
			completed++
		}
	}
	percent := sum / float64(total)
	return providers.LearningProgress{Available: true, Completed: &completed, Total: &total, Percent: &percent}, nil
}
