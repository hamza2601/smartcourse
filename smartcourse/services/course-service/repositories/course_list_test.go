package repositories

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"smartcourse/services/course-service/domain"
	"smartcourse/services/course-service/persistence"
)

func insertCourseAt(t *testing.T, tx *gorm.DB, name, status string, createdAt time.Time) *persistence.CourseDB {
	t.Helper()
	c := &persistence.CourseDB{ID: uuid.New(), Name: name, InstructorID: uuid.New(), Status: status, CreatedAt: createdAt, UpdatedAt: createdAt}
	if err := tx.Create(c).Error; err != nil {
		t.Fatal(err)
	}
	return c
}

func courseIDs(courses []domain.Course) []uuid.UUID {
	out := make([]uuid.UUID, len(courses))
	for i, c := range courses {
		out[i] = c.ID
	}
	return out
}

// The database may already hold ready courses, so the test inserts its own
// far in the future (they sort first) and measures totals relative to before.
func TestListReadyCoursesPaginatesNewestFirst(t *testing.T) {
	repo, tx := testRepo(t)
	ctx := context.Background()

	_, before, err := repo.ListReadyCourses(ctx, 1, 0)
	if err != nil {
		t.Fatal(err)
	}

	base := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	var ready []*persistence.CourseDB
	for i := 0; i < 5; i++ {
		ready = append(ready, insertCourseAt(t, tx, "ready", domain.CourseStatusReady, base.Add(time.Duration(i)*time.Hour)))
	}
	// Other statuses, newer than every ready course: they must never be listed.
	for _, status := range []string{domain.CourseStatusDraft, domain.CourseStatusPublishing, domain.CourseStatusArchived} {
		insertCourseAt(t, tx, status, status, base.Add(24*time.Hour))
	}
	newest := func(i int) uuid.UUID { return ready[len(ready)-1-i].ID }

	page1, total, err := repo.ListReadyCourses(ctx, 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != before+5 {
		t.Fatalf("total = %d, want %d (only ready courses count)", total, before+5)
	}
	if len(page1) != 2 || page1[0].ID != newest(0) || page1[1].ID != newest(1) {
		t.Fatalf("page 1 = %v, want the two newest ready courses", courseIDs(page1))
	}

	page2, total2, err := repo.ListReadyCourses(ctx, 2, 2)
	if err != nil || total2 != total {
		t.Fatalf("page 2: total %d (want %d), err %v", total2, total, err)
	}
	if len(page2) != 2 || page2[0].ID != newest(2) || page2[1].ID != newest(3) {
		t.Fatalf("page 2 = %v, want the next two", courseIDs(page2))
	}

	page3, _, err := repo.ListReadyCourses(ctx, 2, 4)
	if err != nil || len(page3) == 0 || page3[0].ID != newest(4) {
		t.Fatalf("page 3 = %v, err %v; want it to start with the oldest of ours", courseIDs(page3), err)
	}

	all, _, err := repo.ListReadyCourses(ctx, int(total), 0)
	if err != nil || int64(len(all)) != total {
		t.Fatalf("full list: %d rows, err %v; want %d", len(all), err, total)
	}
	for i, c := range all {
		if c.Status != domain.CourseStatusReady {
			t.Fatalf("course %q has status %s", c.Name, c.Status)
		}
		if i > 0 && c.CreatedAt.After(all[i-1].CreatedAt) {
			t.Fatalf("row %d is newer than the row before it", i)
		}
	}

	past, totalPast, err := repo.ListReadyCourses(ctx, 2, int(total)+10)
	if err != nil || len(past) != 0 || totalPast != total {
		t.Fatalf("past the end: %d rows, total %d, err %v", len(past), totalPast, err)
	}
}

func TestListReadyCoursesBreaksTiesByID(t *testing.T) {
	repo, tx := testRepo(t)
	at := time.Date(2101, 1, 1, 0, 0, 0, 0, time.UTC)
	a := insertCourseAt(t, tx, "a", domain.CourseStatusReady, at)
	b := insertCourseAt(t, tx, "b", domain.CourseStatusReady, at)

	got, _, err := repo.ListReadyCourses(context.Background(), 2, 0)
	if err != nil || len(got) != 2 {
		t.Fatalf("got %d rows, err %v", len(got), err)
	}
	first, second := a.ID, b.ID
	if b.ID.String() > a.ID.String() {
		first, second = b.ID, a.ID
	}
	if got[0].ID != first || got[1].ID != second {
		t.Fatalf("ties must be ordered by id descending: got %v, want %v then %v", courseIDs(got), first, second)
	}
}
