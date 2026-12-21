package repositories

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	apperrors "smartcourse/libs/common/errors"
	"smartcourse/services/course-service/domain"
	"smartcourse/services/course-service/persistence"
)

// Same setup as the course repository tests: needs SMARTCOURSE_TEST_DSN, and
// everything runs inside a transaction that is rolled back.
func newContentRepo(t *testing.T) (*ContentRepository, *gorm.DB, uuid.UUID) {
	t.Helper()
	_, tx := testRepo(t)
	return NewContentRepository(tx), tx, insertCourse(t, tx)
}

func insertCourse(t *testing.T, tx *gorm.DB) uuid.UUID {
	t.Helper()
	course := &persistence.CourseDB{ID: uuid.New(), Name: "Go", InstructorID: uuid.New(), Status: domain.CourseStatusDraft}
	if err := tx.Create(course).Error; err != nil {
		t.Fatal(err)
	}
	return course.ID
}

// addModule creates a module; position 0 means "auto".
func addModule(t *testing.T, repo *ContentRepository, courseID uuid.UUID, title string, position int) *domain.Module {
	t.Helper()
	m := &domain.Module{ID: uuid.New(), CourseID: courseID, Title: title, Position: position}
	if err := repo.CreateModule(context.Background(), m); err != nil {
		t.Fatalf("create module %q: %v", title, err)
	}
	return m
}

func addLesson(t *testing.T, repo *ContentRepository, moduleID uuid.UUID, title string, position int) *domain.Lesson {
	t.Helper()
	l := &domain.Lesson{ID: uuid.New(), ModuleID: moduleID, Title: title, Position: position}
	if err := repo.CreateLesson(context.Background(), l); err != nil {
		t.Fatalf("create lesson %q: %v", title, err)
	}
	return l
}

func TestCreateModuleAssignsNextPosition(t *testing.T) {
	repo, tx, courseID := newContentRepo(t)

	for want := 1; want <= 3; want++ {
		if m := addModule(t, repo, courseID, "auto", 0); m.Position != want {
			t.Fatalf("auto position = %d, want %d", m.Position, want)
		}
	}
	// count+1 is the last position an explicit create may use.
	if m := addModule(t, repo, courseID, "explicit", 4); m.Position != 4 {
		t.Fatalf("explicit position = %d, want 4", m.Position)
	}
	if m := addModule(t, repo, courseID, "after explicit", 0); m.Position != 5 {
		t.Fatalf("auto after explicit = %d, want 5", m.Position)
	}
	// Positions are per course.
	if m := addModule(t, repo, insertCourse(t, tx), "other course", 0); m.Position != 1 {
		t.Fatalf("first module of another course = %d, want 1", m.Position)
	}
}

func TestCreateLessonAssignsNextPosition(t *testing.T) {
	repo, tx, courseID := newContentRepo(t)
	module := addModule(t, repo, courseID, "M", 0)

	for want := 1; want <= 3; want++ {
		if l := addLesson(t, repo, module.ID, "auto", 0); l.Position != want {
			t.Fatalf("auto position = %d, want %d", l.Position, want)
		}
	}
	if l := addLesson(t, repo, module.ID, "explicit", 4); l.Position != 4 {
		t.Fatalf("explicit position = %d, want 4", l.Position)
	}
	if l := addLesson(t, repo, module.ID, "after explicit", 0); l.Position != 5 {
		t.Fatalf("auto after explicit = %d, want 5", l.Position)
	}
	// Positions are per module.
	other := addModule(t, repo, insertCourse(t, tx), "M2", 0)
	if l := addLesson(t, repo, other.ID, "first", 0); l.Position != 1 {
		t.Fatalf("first lesson of another module = %d, want 1", l.Position)
	}
}

func TestSamePositionInDifferentParentsIsAllowed(t *testing.T) {
	repo, tx, courseID := newContentRepo(t)

	addModule(t, repo, courseID, "course A", 1)
	addModule(t, repo, insertCourse(t, tx), "course B", 1)

	m1 := addModule(t, repo, courseID, "M", 2)
	m2 := addModule(t, repo, courseID, "M2", 3)
	addLesson(t, repo, m1.ID, "L", 1)
	addLesson(t, repo, m2.ID, "L", 1)
}

func TestDeletingModuleCascadesItsLessons(t *testing.T) {
	repo, tx, courseID := newContentRepo(t)
	ctx := context.Background()

	doomed := addModule(t, repo, courseID, "doomed", 0)
	kept := addModule(t, repo, courseID, "kept", 0)
	addLesson(t, repo, doomed.ID, "L1", 0)
	addLesson(t, repo, doomed.ID, "L2", 0)
	keptLesson := addLesson(t, repo, kept.ID, "L3", 0)

	if err := repo.DeleteModule(ctx, doomed.ID); err != nil {
		t.Fatal(err)
	}

	var lessons int64
	if err := tx.Model(&persistence.LessonDB{}).Where("module_id = ?", doomed.ID).Count(&lessons).Error; err != nil || lessons != 0 {
		t.Fatalf("lessons of the deleted module = %d (err %v), want 0", lessons, err)
	}
	if _, _, err := repo.GetLessonWithCourse(ctx, keptLesson.ID); err != nil {
		t.Fatalf("a lesson of another module was deleted: %v", err)
	}

	var notFound *apperrors.ModuleNotFoundError
	if err := repo.DeleteModule(ctx, doomed.ID); !errors.As(err, &notFound) {
		t.Fatalf("deleting again: want ModuleNotFoundError, got %v", err)
	}
}

func TestGetWithCourse(t *testing.T) {
	repo, tx, courseID := newContentRepo(t)
	ctx := context.Background()
	module := addModule(t, repo, courseID, "M", 0)
	lesson := addLesson(t, repo, module.ID, "L", 0)

	// A second course with its own content, to prove the join picks the right one.
	otherModule := addModule(t, repo, insertCourse(t, tx), "other", 0)
	otherLesson := addLesson(t, repo, otherModule.ID, "other", 0)

	m, course, err := repo.GetModuleWithCourse(ctx, module.ID)
	if err != nil || m.ID != module.ID || course.ID != courseID {
		t.Fatalf("GetModuleWithCourse: module %v course %v err %v; want course %v", m, course, err, courseID)
	}
	l, course, err := repo.GetLessonWithCourse(ctx, lesson.ID)
	if err != nil || l.ID != lesson.ID || course.ID != courseID {
		t.Fatalf("GetLessonWithCourse: lesson %v course %v err %v; want course %v", l, course, err, courseID)
	}
	if _, course, _ := repo.GetLessonWithCourse(ctx, otherLesson.ID); course.ID == courseID {
		t.Fatal("GetLessonWithCourse returned the wrong course")
	}

	var moduleNotFound *apperrors.ModuleNotFoundError
	if _, _, err := repo.GetModuleWithCourse(ctx, uuid.New()); !errors.As(err, &moduleNotFound) {
		t.Fatalf("unknown module: want ModuleNotFoundError, got %v", err)
	}
	var lessonNotFound *apperrors.LessonNotFoundError
	if _, _, err := repo.GetLessonWithCourse(ctx, uuid.New()); !errors.As(err, &lessonNotFound) {
		t.Fatalf("unknown lesson: want LessonNotFoundError, got %v", err)
	}
}

func TestGetCourseContentNestsLessonsInPositionOrder(t *testing.T) {
	repo, tx, courseID := newContentRepo(t)
	ctx := context.Background()

	// Created in reverse, each inserted at the front, so the final order is
	// first, second, empty and the lessons a, b.
	empty := addModule(t, repo, courseID, "empty", 1)
	second := addModule(t, repo, courseID, "second", 1)
	first := addModule(t, repo, courseID, "first", 1)
	addLesson(t, repo, first.ID, "b", 1)
	addLesson(t, repo, first.ID, "a", 1)
	addLesson(t, repo, second.ID, "only", 1)
	addModule(t, repo, insertCourse(t, tx), "another course", 1)

	content, err := repo.GetCourseContent(ctx, courseID)
	if err != nil {
		t.Fatal(err)
	}
	if len(content) != 3 || content[0].ID != first.ID || content[1].ID != second.ID || content[2].ID != empty.ID {
		t.Fatalf("modules not returned in position order for this course: %+v", content)
	}
	if got := []string{content[0].Lessons[0].Title, content[0].Lessons[1].Title}; got[0] != "a" || got[1] != "b" {
		t.Fatalf("lessons not in position order: %v", got)
	}
	if len(content[1].Lessons) != 1 || content[1].Lessons[0].Title != "only" {
		t.Fatalf("second module's lessons: %+v", content[1].Lessons)
	}
	if content[2].Lessons == nil || len(content[2].Lessons) != 0 {
		t.Fatalf("module without lessons should have an empty, non-nil list, got %#v", content[2].Lessons)
	}

	none, err := repo.GetCourseContent(ctx, insertCourse(t, tx))
	if err != nil || none == nil || len(none) != 0 {
		t.Fatalf("course without modules: %#v, %v; want empty non-nil list", none, err)
	}
}

func TestUpdateAndDeleteLesson(t *testing.T) {
	repo, _, courseID := newContentRepo(t)
	ctx := context.Background()
	module := addModule(t, repo, courseID, "M", 0)
	lesson := addLesson(t, repo, module.ID, "old", 0)

	lesson.Title, lesson.Content, lesson.Position = "new", "body", 0 // 0 = position unchanged
	if err := repo.UpdateLesson(ctx, lesson); err != nil {
		t.Fatal(err)
	}
	got, _, err := repo.GetLessonWithCourse(ctx, lesson.ID)
	if err != nil || got.Title != "new" || got.Content != "body" || got.Position != 1 {
		t.Fatalf("after update: %+v, %v", got, err)
	}

	if err := repo.DeleteLesson(ctx, lesson.ID); err != nil {
		t.Fatal(err)
	}
	var lessonNotFound *apperrors.LessonNotFoundError
	if err := repo.DeleteLesson(ctx, lesson.ID); !errors.As(err, &lessonNotFound) {
		t.Fatalf("deleting again: want LessonNotFoundError, got %v", err)
	}
	if err := repo.UpdateLesson(ctx, lesson); !errors.As(err, &lessonNotFound) {
		t.Fatalf("updating a deleted lesson: want LessonNotFoundError, got %v", err)
	}
}

// moduleOrder returns the module titles in position order and fails the test
// unless the positions are exactly 1..n.
func moduleOrder(t *testing.T, repo *ContentRepository, courseID uuid.UUID) []string {
	t.Helper()
	modules, err := repo.ListModules(context.Background(), courseID)
	if err != nil {
		t.Fatal(err)
	}
	titles := make([]string, len(modules))
	for i, m := range modules {
		if m.Position != i+1 {
			t.Fatalf("module %q has position %d, want %d (positions must be contiguous)", m.Title, m.Position, i+1)
		}
		titles[i] = m.Title
	}
	return titles
}

func lessonOrder(t *testing.T, repo *ContentRepository, moduleID uuid.UUID) []string {
	t.Helper()
	lessons, err := repo.ListLessons(context.Background(), moduleID)
	if err != nil {
		t.Fatal(err)
	}
	titles := make([]string, len(lessons))
	for i, l := range lessons {
		if l.Position != i+1 {
			t.Fatalf("lesson %q has position %d, want %d (positions must be contiguous)", l.Title, l.Position, i+1)
		}
		titles[i] = l.Title
	}
	return titles
}

func sameOrder(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func moveModule(t *testing.T, repo *ContentRepository, m *domain.Module, position int) {
	t.Helper()
	m.Position = position
	if err := repo.UpdateModule(context.Background(), m); err != nil {
		t.Fatalf("move module %q to %d: %v", m.Title, position, err)
	}
}

func moveLesson(t *testing.T, repo *ContentRepository, l *domain.Lesson, position int) {
	t.Helper()
	l.Position = position
	if err := repo.UpdateLesson(context.Background(), l); err != nil {
		t.Fatalf("move lesson %q to %d: %v", l.Title, position, err)
	}
}

func TestCreateInTheMiddleShiftsSiblings(t *testing.T) {
	repo, tx, courseID := newContentRepo(t)
	addModule(t, repo, courseID, "A", 0)
	addModule(t, repo, courseID, "B", 0)
	addModule(t, repo, courseID, "C", 0)

	if x := addModule(t, repo, courseID, "X", 1); x.Position != 1 {
		t.Fatalf("X position = %d, want 1", x.Position)
	}
	sameOrder(t, "modules after insert at 1", moduleOrder(t, repo, courseID), "X", "A", "B", "C")
	addModule(t, repo, courseID, "Y", 3)
	sameOrder(t, "modules after insert at 3", moduleOrder(t, repo, courseID), "X", "A", "Y", "B", "C")
	addModule(t, repo, courseID, "Z", 6) // count+1: appended
	sameOrder(t, "modules after insert at count+1", moduleOrder(t, repo, courseID), "X", "A", "Y", "B", "C", "Z")

	module := addModule(t, repo, insertCourse(t, tx), "M", 0)
	addLesson(t, repo, module.ID, "l1", 0)
	addLesson(t, repo, module.ID, "l2", 0)
	addLesson(t, repo, module.ID, "l3", 0)
	addLesson(t, repo, module.ID, "front", 1)
	addLesson(t, repo, module.ID, "mid", 3)
	sameOrder(t, "lessons", lessonOrder(t, repo, module.ID), "front", "l1", "mid", "l2", "l3")
}

func TestMoveUpAndDownShiftsTheOthers(t *testing.T) {
	repo, tx, courseID := newContentRepo(t)
	addModule(t, repo, courseID, "A", 0)
	b := addModule(t, repo, courseID, "B", 0)
	addModule(t, repo, courseID, "C", 0)
	d := addModule(t, repo, courseID, "D", 0)

	moveModule(t, repo, d, 1) // up, to the front
	sameOrder(t, "after D to 1", moduleOrder(t, repo, courseID), "D", "A", "B", "C")
	moveModule(t, repo, d, 4) // down, to the end
	sameOrder(t, "after D to 4", moduleOrder(t, repo, courseID), "A", "B", "C", "D")
	moveModule(t, repo, b, 3) // down by one
	sameOrder(t, "after B to 3", moduleOrder(t, repo, courseID), "A", "C", "B", "D")
	moveModule(t, repo, d, 2) // up by two
	sameOrder(t, "after D to 2", moduleOrder(t, repo, courseID), "A", "D", "C", "B")
	moveModule(t, repo, d, 2) // its own position: nothing changes
	sameOrder(t, "after D to its own position", moduleOrder(t, repo, courseID), "A", "D", "C", "B")

	module := addModule(t, repo, insertCourse(t, tx), "M", 0)
	l1 := addLesson(t, repo, module.ID, "l1", 0)
	addLesson(t, repo, module.ID, "l2", 0)
	l3 := addLesson(t, repo, module.ID, "l3", 0)
	moveLesson(t, repo, l3, 1)
	sameOrder(t, "lessons after l3 to 1", lessonOrder(t, repo, module.ID), "l3", "l1", "l2")
	moveLesson(t, repo, l3, 3)
	sameOrder(t, "lessons after l3 to 3", lessonOrder(t, repo, module.ID), "l1", "l2", "l3")
	moveLesson(t, repo, l1, 2)
	sameOrder(t, "lessons after l1 to 2", lessonOrder(t, repo, module.ID), "l2", "l1", "l3")
}

// Moving an item next to another one swaps the two. Before the unique
// constraints were deferrable this was rejected in the middle of the update.
func TestSwapStyleMove(t *testing.T) {
	repo, tx, courseID := newContentRepo(t)
	a := addModule(t, repo, courseID, "A", 0)
	b := addModule(t, repo, courseID, "B", 0)
	addModule(t, repo, courseID, "C", 0)

	moveModule(t, repo, a, 2)
	sameOrder(t, "after A to 2", moduleOrder(t, repo, courseID), "B", "A", "C")
	moveModule(t, repo, b, 2)
	sameOrder(t, "after B to 2", moduleOrder(t, repo, courseID), "A", "B", "C")

	module := addModule(t, repo, insertCourse(t, tx), "M", 0)
	l1 := addLesson(t, repo, module.ID, "l1", 0)
	addLesson(t, repo, module.ID, "l2", 0)
	moveLesson(t, repo, l1, 2)
	sameOrder(t, "lessons after swap", lessonOrder(t, repo, module.ID), "l2", "l1")
}

func TestTitleOnlyUpdateKeepsPositions(t *testing.T) {
	repo, _, courseID := newContentRepo(t)
	addModule(t, repo, courseID, "A", 0)
	b := addModule(t, repo, courseID, "B", 0)

	b.Title, b.Position = "B2", 0 // 0 = leave the position alone
	if err := repo.UpdateModule(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	sameOrder(t, "modules", moduleOrder(t, repo, courseID), "A", "B2")
}

func TestDeleteClosesTheGap(t *testing.T) {
	repo, tx, courseID := newContentRepo(t)
	ctx := context.Background()
	a := addModule(t, repo, courseID, "A", 0)
	b := addModule(t, repo, courseID, "B", 0)
	addModule(t, repo, courseID, "C", 0)
	d := addModule(t, repo, courseID, "D", 0)
	addLesson(t, repo, b.ID, "lesson of B", 0)

	if err := repo.DeleteModule(ctx, b.ID); err != nil { // middle, with a lesson
		t.Fatal(err)
	}
	sameOrder(t, "after deleting B", moduleOrder(t, repo, courseID), "A", "C", "D")
	if err := repo.DeleteModule(ctx, a.ID); err != nil { // first
		t.Fatal(err)
	}
	sameOrder(t, "after deleting A", moduleOrder(t, repo, courseID), "C", "D")
	if err := repo.DeleteModule(ctx, d.ID); err != nil { // last
		t.Fatal(err)
	}
	sameOrder(t, "after deleting D", moduleOrder(t, repo, courseID), "C")

	module := addModule(t, repo, insertCourse(t, tx), "M", 0)
	l1 := addLesson(t, repo, module.ID, "l1", 0)
	l2 := addLesson(t, repo, module.ID, "l2", 0)
	addLesson(t, repo, module.ID, "l3", 0)
	if err := repo.DeleteLesson(ctx, l2.ID); err != nil {
		t.Fatal(err)
	}
	sameOrder(t, "lessons after deleting l2", lessonOrder(t, repo, module.ID), "l1", "l3")
	if err := repo.DeleteLesson(ctx, l1.ID); err != nil {
		t.Fatal(err)
	}
	sameOrder(t, "lessons after deleting l1", lessonOrder(t, repo, module.ID), "l3")
}

func TestOutOfRangePositionsAreRejected(t *testing.T) {
	repo, tx, courseID := newContentRepo(t)
	ctx := context.Background()
	a := addModule(t, repo, courseID, "A", 0)
	addModule(t, repo, courseID, "B", 0)
	module := addModule(t, repo, insertCourse(t, tx), "M", 0)
	l1 := addLesson(t, repo, module.ID, "l1", 0)
	addLesson(t, repo, module.ID, "l2", 0)

	expect := func(what string, err error, position, min, max int) {
		t.Helper()
		var rng *apperrors.PositionOutOfRangeError
		if !errors.As(err, &rng) || rng.Position != position || rng.Min != min || rng.Max != max {
			t.Fatalf("%s: want PositionOutOfRangeError(position %d, %d..%d), got %v", what, position, min, max, err)
		}
	}

	expect("create module past count+1", repo.CreateModule(ctx, &domain.Module{ID: uuid.New(), CourseID: courseID, Title: "x", Position: 4}), 4, 1, 3)
	expect("create module at -1", repo.CreateModule(ctx, &domain.Module{ID: uuid.New(), CourseID: courseID, Title: "x", Position: -1}), -1, 1, 3)
	a.Position = 3
	expect("move module past the count", repo.UpdateModule(ctx, a), 3, 1, 2)
	a.Position = -1
	expect("move module to -1", repo.UpdateModule(ctx, a), -1, 1, 2)
	expect("create lesson past count+1", repo.CreateLesson(ctx, &domain.Lesson{ID: uuid.New(), ModuleID: module.ID, Title: "x", Position: 4}), 4, 1, 3)
	l1.Position = 3
	expect("move lesson past the count", repo.UpdateLesson(ctx, l1), 3, 1, 2)

	// Nothing was written by the rejected calls.
	sameOrder(t, "modules", moduleOrder(t, repo, courseID), "A", "B")
	sameOrder(t, "lessons", lessonOrder(t, repo, module.ID), "l1", "l2")
}

// Courses created before positions were kept contiguous may have gaps. The
// range rules compare against the actual count, and the moves still work.
func TestLegacyGapsBehaveSensibly(t *testing.T) {
	repo, tx, courseID := newContentRepo(t)
	ctx := context.Background()
	ids := map[string]uuid.UUID{}
	for title, pos := range map[string]int{"p1": 1, "p2": 2, "p10": 10} {
		m := &persistence.ModuleDB{ID: uuid.New(), CourseID: courseID, Title: title, Position: pos}
		if err := tx.Create(m).Error; err != nil {
			t.Fatal(err)
		}
		ids[title] = m.ID
	}
	get := func(title string) *domain.Module {
		m, _, err := repo.GetModuleWithCourse(ctx, ids[title])
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	positions := func() string {
		modules, err := repo.ListModules(ctx, courseID)
		if err != nil {
			t.Fatal(err)
		}
		out := ""
		for _, m := range modules {
			out += fmt.Sprintf("%s=%d ", m.Title, m.Position)
		}
		return out
	}

	// Asking for the position the module already has is not a move.
	m := get("p10")
	m.Position = 10
	if err := repo.UpdateModule(ctx, m); err != nil {
		t.Fatalf("no-op move of the module at position 10: %v", err)
	}
	// The count is 3, so 4 is the last valid insert position; 10 becomes 11.
	addModule(t, repo, courseID, "new", 4)
	if got := positions(); got != "p1=1 p2=2 new=4 p10=11 " {
		t.Fatalf("after insert at 4: %s", got)
	}
	// Moving the module at 11 to 3 (count is 4) shifts what is in [3, 11).
	moveModule(t, repo, get("p10"), 3)
	if got := positions(); got != "p1=1 p2=2 p10=3 new=5 " {
		t.Fatalf("after moving p10 to 3: %s", got)
	}
	var rng *apperrors.PositionOutOfRangeError
	over := get("p1")
	over.Position = 5
	if err := repo.UpdateModule(ctx, over); !errors.As(err, &rng) || rng.Max != 4 {
		t.Fatalf("position 5 with 4 modules: want PositionOutOfRangeError(max 4), got %v", err)
	}
}

// The unique constraints are deferred, so a true duplicate only fails when the
// transaction commits. This test therefore commits for real (every other test
// rolls back) and removes its rows afterwards.
func TestDeferredConstraintRejectsADuplicateAtCommit(t *testing.T) {
	dsn := os.Getenv("SMARTCOURSE_TEST_DSN")
	if dsn == "" {
		t.Skip("SMARTCOURSE_TEST_DSN not set; skipping database test")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	course := &persistence.CourseDB{ID: uuid.New(), Name: "deferred", InstructorID: uuid.New(), Status: domain.CourseStatusDraft}
	if err := db.Create(course).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Delete(&persistence.CourseDB{}, "id = ?", course.ID) // modules cascade
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})

	insideTx := int64(-1)
	err = db.Transaction(func(tx *gorm.DB) error {
		for _, title := range []string{"first", "second"} {
			m := &persistence.ModuleDB{ID: uuid.New(), CourseID: course.ID, Title: title, Position: 1}
			if err := tx.Create(m).Error; err != nil {
				return err // a non-deferred constraint would fail here
			}
		}
		return tx.Model(&persistence.ModuleDB{}).Where("course_id = ?", course.ID).Count(&insideTx).Error
	})
	if insideTx != 2 {
		t.Fatalf("both duplicates should be accepted inside the transaction (deferred check), saw %d", insideTx)
	}
	if !isDuplicateKey(err) {
		t.Fatalf("COMMIT should fail with SQLSTATE 23505, got %v", err)
	}
	var conflict *apperrors.PositionConflictError
	if mapped := contentWriteError(err, "create module", 1); !errors.As(mapped, &conflict) || conflict.Position != 1 {
		t.Fatalf("the commit error should map to PositionConflictError(1), got %v", mapped)
	}

	var left int64
	db.Model(&persistence.ModuleDB{}).Where("course_id = ?", course.ID).Count(&left)
	if left != 0 {
		t.Fatalf("the failed commit left %d modules behind", left)
	}
}
