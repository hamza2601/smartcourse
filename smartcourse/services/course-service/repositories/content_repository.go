package repositories

import (
	"context"
	"errors"
	"math"

	"github.com/google/uuid"
	"gorm.io/gorm"

	apperrors "smartcourse/libs/common/errors"
	"smartcourse/services/course-service/domain"
	"smartcourse/services/course-service/mappers"
	"smartcourse/services/course-service/persistence"
)

type ContentRepository struct {
	DB *gorm.DB
}

func NewContentRepository(db *gorm.DB) *ContentRepository {
	return &ContentRepository{DB: db}
}

// CreateModule inserts a module and keeps the course's positions contiguous, in
// one transaction that first locks the course row so concurrent reorders
// serialise. A zero Position means "omitted": the module is appended
// (MAX(position)+1). Otherwise Position must be between 1 and the module count
// plus one, and the modules from that position on move up by one.
func (r *ContentRepository) CreateModule(ctx context.Context, module *domain.Module) error {
	moduleDB := mappers.ModuleToPersistence(module)
	if moduleDB.ID == uuid.Nil {
		moduleDB.ID = uuid.New()
	}

	err := r.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockRow(tx, courseTable, moduleDB.CourseID); err != nil {
			return err
		}
		count, err := siblingCount(tx, moduleTable, "course_id", moduleDB.CourseID)
		if err != nil {
			return err
		}
		if moduleDB.Position == 0 {
			if err := tx.Model(&persistence.ModuleDB{}).
				Where("course_id = ?", moduleDB.CourseID).
				Select("COALESCE(MAX(position), 0) + 1").
				Scan(&moduleDB.Position).Error; err != nil {
				return err
			}
		} else {
			if moduleDB.Position < 1 || moduleDB.Position > count+1 {
				return &apperrors.PositionOutOfRangeError{Position: moduleDB.Position, Min: 1, Max: count + 1}
			}
			if err := shiftSiblings(tx, moduleTable, "course_id", moduleDB.CourseID, moduleDB.Position, maxPosition, 1); err != nil {
				return err
			}
		}
		return tx.Create(moduleDB).Error
	})
	switch {
	case err == nil:
	case errors.Is(err, gorm.ErrRecordNotFound):
		return &apperrors.CourseNotFoundError{CourseID: moduleDB.CourseID}
	default:
		return contentWriteError(err, "create module", moduleDB.Position)
	}
	*module = *mappers.ModuleDBToDomain(moduleDB)
	return nil
}

func (r *ContentRepository) ListModules(ctx context.Context, courseID uuid.UUID) ([]domain.Module, error) {
	var modulesDB []persistence.ModuleDB
	if err := r.DB.WithContext(ctx).Where("course_id = ?", courseID).Order("position").Find(&modulesDB).Error; err != nil {
		return nil, &apperrors.DatabaseError{Operation: "list modules", Err: err}
	}
	modules := make([]domain.Module, len(modulesDB))
	for i := range modulesDB {
		modules[i] = *mappers.ModuleDBToDomain(&modulesDB[i])
	}
	return modules, nil
}

// GetModuleWithCourse returns the module and the course it belongs to.
func (r *ContentRepository) GetModuleWithCourse(ctx context.Context, moduleID uuid.UUID) (*domain.Module, *domain.Course, error) {
	db := r.DB.WithContext(ctx)

	var moduleDB persistence.ModuleDB
	if err := db.Where("id = ?", moduleID).First(&moduleDB).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, &apperrors.ModuleNotFoundError{ModuleID: moduleID}
		}
		return nil, nil, &apperrors.DatabaseError{Operation: "get module", Err: err}
	}

	var courseDB persistence.CourseDB
	if err := db.Where("id = ?", moduleDB.CourseID).First(&courseDB).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// Deleted between the two reads; its modules went with it.
			return nil, nil, &apperrors.ModuleNotFoundError{ModuleID: moduleID}
		}
		return nil, nil, &apperrors.DatabaseError{Operation: "get course of module", Err: err}
	}
	return mappers.ModuleDBToDomain(&moduleDB), mappers.CourseDBToDomain(&courseDB), nil
}

// UpdateModule changes the title and, when module.Position is non-zero and
// differs from the stored position, moves the module there (1 to the module
// count), shifting the modules in between by one. A zero Position leaves the
// position alone. The course row is locked first, so concurrent reorders
// serialise; the stored position is read under that lock.
func (r *ContentRepository) UpdateModule(ctx context.Context, module *domain.Module) error {
	var moduleDB persistence.ModuleDB
	err := r.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current persistence.ModuleDB
		if err := tx.Where("id = ?", module.ID).First(&current).Error; err != nil {
			return err
		}
		if err := lockRow(tx, courseTable, current.CourseID); err != nil {
			return err
		}
		// Re-read under the lock: the module may have moved or vanished.
		if err := tx.Where("id = ?", module.ID).First(&current).Error; err != nil {
			return err
		}

		updates := map[string]any{"title": module.Title}
		if module.Position != 0 && module.Position != current.Position {
			count, err := siblingCount(tx, moduleTable, "course_id", current.CourseID)
			if err != nil {
				return err
			}
			if module.Position < 1 || module.Position > count {
				return &apperrors.PositionOutOfRangeError{Position: module.Position, Min: 1, Max: count}
			}
			if err := moveSibling(tx, moduleTable, "course_id", current.CourseID, current.Position, module.Position); err != nil {
				return err
			}
			updates["position"] = module.Position
		}
		if err := tx.Model(&persistence.ModuleDB{}).Where("id = ?", module.ID).Updates(updates).Error; err != nil {
			return err
		}
		return tx.Where("id = ?", module.ID).First(&moduleDB).Error
	})
	switch {
	case err == nil:
	case errors.Is(err, gorm.ErrRecordNotFound):
		return &apperrors.ModuleNotFoundError{ModuleID: module.ID}
	default:
		return contentWriteError(err, "update module", module.Position)
	}
	*module = *mappers.ModuleDBToDomain(&moduleDB)
	return nil
}

// DeleteModule removes the module (its lessons go with it, ON DELETE CASCADE)
// and closes the gap by moving the later modules down by one.
func (r *ContentRepository) DeleteModule(ctx context.Context, moduleID uuid.UUID) error {
	err := r.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current persistence.ModuleDB
		if err := tx.Where("id = ?", moduleID).First(&current).Error; err != nil {
			return err
		}
		if err := lockRow(tx, courseTable, current.CourseID); err != nil {
			return err
		}
		if err := tx.Where("id = ?", moduleID).First(&current).Error; err != nil {
			return err
		}
		if err := tx.Where("id = ?", moduleID).Delete(&persistence.ModuleDB{}).Error; err != nil {
			return err
		}
		return shiftSiblings(tx, moduleTable, "course_id", current.CourseID, current.Position+1, maxPosition, -1)
	})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, gorm.ErrRecordNotFound):
		return &apperrors.ModuleNotFoundError{ModuleID: moduleID}
	default:
		return contentWriteError(err, "delete module", 0)
	}
}

// CreateLesson inserts a lesson and keeps the module's positions contiguous, in
// one transaction that first locks the module row. A zero Position means
// "omitted": the lesson is appended (MAX(position)+1). Otherwise Position must
// be between 1 and the lesson count plus one, and the lessons from that
// position on move up by one.
func (r *ContentRepository) CreateLesson(ctx context.Context, lesson *domain.Lesson) error {
	lessonDB := mappers.LessonToPersistence(lesson)
	if lessonDB.ID == uuid.Nil {
		lessonDB.ID = uuid.New()
	}

	err := r.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockRow(tx, moduleTable, lessonDB.ModuleID); err != nil {
			return err
		}
		count, err := siblingCount(tx, lessonTable, "module_id", lessonDB.ModuleID)
		if err != nil {
			return err
		}
		if lessonDB.Position == 0 {
			if err := tx.Model(&persistence.LessonDB{}).
				Where("module_id = ?", lessonDB.ModuleID).
				Select("COALESCE(MAX(position), 0) + 1").
				Scan(&lessonDB.Position).Error; err != nil {
				return err
			}
		} else {
			if lessonDB.Position < 1 || lessonDB.Position > count+1 {
				return &apperrors.PositionOutOfRangeError{Position: lessonDB.Position, Min: 1, Max: count + 1}
			}
			if err := shiftSiblings(tx, lessonTable, "module_id", lessonDB.ModuleID, lessonDB.Position, maxPosition, 1); err != nil {
				return err
			}
		}
		return tx.Create(lessonDB).Error
	})
	switch {
	case err == nil:
	case errors.Is(err, gorm.ErrRecordNotFound):
		return &apperrors.ModuleNotFoundError{ModuleID: lessonDB.ModuleID}
	default:
		return contentWriteError(err, "create lesson", lessonDB.Position)
	}
	*lesson = *mappers.LessonDBToDomain(lessonDB)
	return nil
}

func (r *ContentRepository) ListLessons(ctx context.Context, moduleID uuid.UUID) ([]domain.Lesson, error) {
	var lessonsDB []persistence.LessonDB
	if err := r.DB.WithContext(ctx).Where("module_id = ?", moduleID).Order("position").Find(&lessonsDB).Error; err != nil {
		return nil, &apperrors.DatabaseError{Operation: "list lessons", Err: err}
	}
	lessons := make([]domain.Lesson, len(lessonsDB))
	for i := range lessonsDB {
		lessons[i] = *mappers.LessonDBToDomain(&lessonsDB[i])
	}
	return lessons, nil
}

// GetLessonWithCourse returns the lesson and its course, found by joining
// lessons -> modules -> courses.
func (r *ContentRepository) GetLessonWithCourse(ctx context.Context, lessonID uuid.UUID) (*domain.Lesson, *domain.Course, error) {
	db := r.DB.WithContext(ctx)

	var lessonDB persistence.LessonDB
	if err := db.Where("id = ?", lessonID).First(&lessonDB).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, &apperrors.LessonNotFoundError{LessonID: lessonID}
		}
		return nil, nil, &apperrors.DatabaseError{Operation: "get lesson", Err: err}
	}

	var courseDB persistence.CourseDB
	if err := db.
		Joins("JOIN course_service.modules m ON m.course_id = course_service.courses.id").
		Joins("JOIN course_service.lessons l ON l.module_id = m.id").
		Where("l.id = ?", lessonID).
		First(&courseDB).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// Deleted between the two reads; its lessons went with it.
			return nil, nil, &apperrors.LessonNotFoundError{LessonID: lessonID}
		}
		return nil, nil, &apperrors.DatabaseError{Operation: "get course of lesson", Err: err}
	}
	return mappers.LessonDBToDomain(&lessonDB), mappers.CourseDBToDomain(&courseDB), nil
}

// UpdateLesson changes the title and content and, when lesson.Position is
// non-zero and differs from the stored position, moves the lesson there (1 to
// the lesson count), shifting the lessons in between by one. A zero Position
// leaves the position alone. The module row is locked first, so concurrent
// reorders serialise; the stored position is read under that lock.
func (r *ContentRepository) UpdateLesson(ctx context.Context, lesson *domain.Lesson) error {
	var lessonDB persistence.LessonDB
	err := r.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current persistence.LessonDB
		if err := tx.Where("id = ?", lesson.ID).First(&current).Error; err != nil {
			return err
		}
		if err := lockRow(tx, moduleTable, current.ModuleID); err != nil {
			return err
		}
		// Re-read under the lock: the lesson may have moved or vanished.
		if err := tx.Where("id = ?", lesson.ID).First(&current).Error; err != nil {
			return err
		}

		updates := map[string]any{"title": lesson.Title, "content": lesson.Content}
		if lesson.Position != 0 && lesson.Position != current.Position {
			count, err := siblingCount(tx, lessonTable, "module_id", current.ModuleID)
			if err != nil {
				return err
			}
			if lesson.Position < 1 || lesson.Position > count {
				return &apperrors.PositionOutOfRangeError{Position: lesson.Position, Min: 1, Max: count}
			}
			if err := moveSibling(tx, lessonTable, "module_id", current.ModuleID, current.Position, lesson.Position); err != nil {
				return err
			}
			updates["position"] = lesson.Position
		}
		if err := tx.Model(&persistence.LessonDB{}).Where("id = ?", lesson.ID).Updates(updates).Error; err != nil {
			return err
		}
		return tx.Where("id = ?", lesson.ID).First(&lessonDB).Error
	})
	switch {
	case err == nil:
	case errors.Is(err, gorm.ErrRecordNotFound):
		return &apperrors.LessonNotFoundError{LessonID: lesson.ID}
	default:
		return contentWriteError(err, "update lesson", lesson.Position)
	}
	*lesson = *mappers.LessonDBToDomain(&lessonDB)
	return nil
}

// DeleteLesson removes the lesson and closes the gap by moving the later
// lessons of the module down by one.
func (r *ContentRepository) DeleteLesson(ctx context.Context, lessonID uuid.UUID) error {
	err := r.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current persistence.LessonDB
		if err := tx.Where("id = ?", lessonID).First(&current).Error; err != nil {
			return err
		}
		if err := lockRow(tx, moduleTable, current.ModuleID); err != nil {
			return err
		}
		if err := tx.Where("id = ?", lessonID).First(&current).Error; err != nil {
			return err
		}
		if err := tx.Where("id = ?", lessonID).Delete(&persistence.LessonDB{}).Error; err != nil {
			return err
		}
		return shiftSiblings(tx, lessonTable, "module_id", current.ModuleID, current.Position+1, maxPosition, -1)
	})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, gorm.ErrRecordNotFound):
		return &apperrors.LessonNotFoundError{LessonID: lessonID}
	default:
		return contentWriteError(err, "delete lesson", 0)
	}
}

// GetCourseContent returns the course's modules, each with its lessons, both
// ordered by position. Modules without lessons get an empty (non-nil) list.
func (r *ContentRepository) GetCourseContent(ctx context.Context, courseID uuid.UUID) ([]domain.ModuleWithLessons, error) {
	db := r.DB.WithContext(ctx)

	var modulesDB []persistence.ModuleDB
	if err := db.Where("course_id = ?", courseID).Order("position").Find(&modulesDB).Error; err != nil {
		return nil, &apperrors.DatabaseError{Operation: "get course content", Err: err}
	}

	content := make([]domain.ModuleWithLessons, len(modulesDB))
	indexByModule := make(map[uuid.UUID]int, len(modulesDB))
	moduleIDs := make([]uuid.UUID, len(modulesDB))
	for i := range modulesDB {
		content[i] = domain.ModuleWithLessons{Module: *mappers.ModuleDBToDomain(&modulesDB[i]), Lessons: []domain.Lesson{}}
		indexByModule[modulesDB[i].ID] = i
		moduleIDs[i] = modulesDB[i].ID
	}
	if len(moduleIDs) == 0 {
		return content, nil
	}

	var lessonsDB []persistence.LessonDB
	if err := db.Where("module_id IN ?", moduleIDs).Order("position").Find(&lessonsDB).Error; err != nil {
		return nil, &apperrors.DatabaseError{Operation: "get course content lessons", Err: err}
	}
	for i := range lessonsDB {
		m := indexByModule[lessonsDB[i].ModuleID]
		content[m].Lessons = append(content[m].Lessons, *mappers.LessonDBToDomain(&lessonsDB[i]))
	}
	return content, nil
}

const (
	courseTable = "course_service.courses"
	moduleTable = "course_service.modules"
	lessonTable = "course_service.lessons"

	// maxPosition is the upper bound of the INT position columns.
	maxPosition = math.MaxInt32
)

// lockRow locks one row of table (a parent of the rows being reordered) until
// the transaction ends, so concurrent position changes under it serialise. It
// returns gorm.ErrRecordNotFound if the row does not exist.
func lockRow(tx *gorm.DB, table string, id uuid.UUID) error {
	result := tx.Raw("SELECT id FROM "+table+" WHERE id = ? FOR UPDATE", id).Scan(&struct{ ID uuid.UUID }{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func siblingCount(tx *gorm.DB, table, parentColumn string, parentID uuid.UUID) (int, error) {
	var n int64
	err := tx.Table(table).Where(parentColumn+" = ?", parentID).Count(&n).Error
	return int(n), err
}

// shiftSiblings adds delta to the position of every row of the parent whose
// position is between from and to (inclusive). It touches only position; the
// unique constraints are deferred, so the rows may overlap until commit.
func shiftSiblings(tx *gorm.DB, table, parentColumn string, parentID uuid.UUID, from, to, delta int) error {
	return tx.Exec(
		"UPDATE "+table+" SET position = position + ? WHERE "+parentColumn+" = ? AND position >= ? AND position <= ?",
		delta, parentID, from, to).Error
}

// moveSibling makes room for a row moving from position `from` to `to` by
// shifting the rows in between by one; the caller then sets the row's position.
func moveSibling(tx *gorm.DB, table, parentColumn string, parentID uuid.UUID, from, to int) error {
	if to > from {
		return shiftSiblings(tx, table, parentColumn, parentID, from+1, to, -1)
	}
	return shiftSiblings(tx, table, parentColumn, parentID, to, from-1, 1)
}

// contentWriteError converts a failed content write into a typed error. A
// unique violation (from a statement or from COMMIT, where the deferred
// constraints are checked) is the safety net: normal operations shift siblings
// and never reach it.
func contentWriteError(err error, operation string, position int) error {
	var outOfRange *apperrors.PositionOutOfRangeError
	if errors.As(err, &outOfRange) {
		return err
	}
	if isDuplicateKey(err) {
		return &apperrors.PositionConflictError{Position: position}
	}
	return &apperrors.DatabaseError{Operation: operation, Err: err}
}
