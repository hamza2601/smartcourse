package schemas_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"smartcourse/services/course-service/domain"
	"smartcourse/services/course-service/schemas"
)

func compile(t *testing.T, name, doc string) *jsonschema.Schema {
	t.Helper()
	parsed, err := jsonschema.UnmarshalJSON(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("%s is not valid JSON: %v", name, err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(name+".json", parsed); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile(name + ".json")
	if err != nil {
		t.Fatalf("%s is not a valid schema: %v", name, err)
	}
	return s
}

// Every event type the service emits has a schema, no schema is orphaned, and
// the real payload struct validates against it (an empty object must not).
func TestSchemasMatchThePayloadStructs(t *testing.T) {
	loaded, err := schemas.Load()
	if err != nil {
		t.Fatal(err)
	}
	limit := 30
	payloads := map[string][]any{
		domain.EventCourseCreated: {
			domain.CourseCreatedPayload{CourseID: uuid.New(), InstructorID: uuid.New(), Name: "Go", Status: domain.CourseStatusDraft},
			domain.CourseCreatedPayload{CourseID: uuid.New(), InstructorID: uuid.New(), Name: "Go", Status: domain.CourseStatusDraft, EnrollmentLimit: &limit},
		},
		domain.EventCoursePublished: {
			domain.CoursePublishedPayload{CourseID: uuid.New(), InstructorID: uuid.New(), Name: "Go"},
			domain.CoursePublishedPayload{CourseID: uuid.New(), InstructorID: uuid.New(), Name: "Go", EnrollmentLimit: &limit},
		},
		domain.EventCoursePublishFailed: {
			domain.CoursePublishFailedPayload{CourseID: uuid.New(), InstructorID: uuid.New(), Reason: "course validation failed: course has no modules"},
		},
	}
	if len(loaded) != len(payloads) {
		t.Fatalf("%d schemas but %d event types", len(loaded), len(payloads))
	}
	for eventType, samples := range payloads {
		doc, ok := loaded[eventType]
		if !ok {
			t.Fatalf("no schema for %s", eventType)
		}
		schema := compile(t, eventType, doc)

		for _, payload := range samples {
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			instance, err := jsonschema.UnmarshalJSON(strings.NewReader(string(raw)))
			if err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(instance); err != nil {
				t.Errorf("%s payload %s does not match its schema: %v", eventType, raw, err)
			}
		}
		if err := schema.Validate(map[string]any{}); err == nil {
			t.Errorf("%s schema accepts an empty object", eventType)
		}
	}
}
