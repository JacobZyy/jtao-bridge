package meegle

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestCurrentUser(t *testing.T) {
	for _, tc := range []struct {
		data string
		want UserInfo
	}{
		{`{"user_key":9007199254740993,"name_cn":" 李明 ","name_en":"Ming","email":"me@example.invalid","avatar_url":"https://img.test/me"}`,
			UserInfo{UserKey: "9007199254740993", Name: "李明", Email: "me@example.invalid", AvatarURL: "https://img.test/me"}},
		{`{"name_cn":"", "name_en":"Taylor","email":"me@example.invalid"}`, UserInfo{Name: "Taylor", Email: "me@example.invalid"}},
	} {
		client := New("custom", runnerFunc(func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
			if binary != "custom" || !slices.Equal(args, []string{"user", "me", "--format", "json", "--envelope"}) {
				t.Fatalf("unexpected command %s %q", binary, args)
			}
			return []byte(`{"data":` + tc.data + `}`), nil, nil
		}))
		if user, err := client.CurrentUser(t.Context()); err != nil || user != tc.want {
			t.Errorf("CurrentUser = %+v, %v, want %+v", user, err, tc.want)
		}
	}
}

func TestGetBugSnapshot(t *testing.T) {
	wantArgs := []string{"workitem", "get", "--project-key", "project", "--work-item-id", "42", "--work-item-type-key", "issue",
		"--fields", "current_status_operator,_field_linked_story", "--format", "json", "--envelope"}
	client := New("", runnerFunc(func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
		if binary != "meegle" || !slices.Equal(args, wantArgs) {
			t.Fatalf("unexpected command %s %q", binary, args)
		}
		return []byte(`{"data":{
			"work_item_attribute":{"work_item_status":{"key":"OPEN","name":"打开"},"role_members":[
				{"role_key":"reporter","members":[{"key":"qa","name":"QA"}]},
				{"role_key":"operator","members":[{"user_key":"owner","name_en":"Owner"}]}
			]},
			"work_item_fields":[
				{"key":"work_item_status","value":"CLOSED"},
				{"key":"current_status_operator","value":[{"key":"dev","name":"Dev","email":"dev@example.invalid"},{"key":"other"}]},
				{"key":"_field_linked_story","value":{"id":9007199254740993,"name":"Checkout"}}
			]}}`), nil, nil
	}))
	got, err := client.GetBugSnapshot(t.Context(), "project", "42")
	want := BugSnapshot{
		StatusKey: "OPEN", StatusName: "打开", Reporter: UserInfo{UserKey: "qa", Name: "QA"},
		RoleOperators:          []UserInfo{{UserKey: "owner", Name: "Owner"}},
		CurrentStatusOperators: []UserInfo{{UserKey: "dev", Name: "Dev", Email: "dev@example.invalid"}, {UserKey: "other"}},
		LinkedStoryID:          "9007199254740993", LinkedStoryName: "Checkout",
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("GetBugSnapshot = %+v, %v, want %+v", got, err, want)
	}
}

func TestIssueReadFallbackOnlyForUnsupportedTypeFlag(t *testing.T) {
	for _, tc := range []struct {
		message string
		retry   bool
	}{
		{"unknown flag: --work-item-type-key", true},
		{"permission denied", false},
	} {
		calls := 0
		client := New("", runnerFunc(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
			calls++
			want := []string{"workitem", "get", "--project-key", "project", "--work-item-id", "42"}
			if calls == 1 {
				want = append(want, "--work-item-type-key", "issue")
			}
			want = append(want, "--fields", "current_status_operator,_field_linked_story", "--format", "json", "--envelope")
			if !slices.Equal(args, want) {
				t.Fatalf("call %d = %q, want %q", calls, args, want)
			}
			if calls == 1 {
				return nil, []byte(tc.message), errors.New("exit status 1")
			}
			return []byte(`{"data":{"work_item_fields":{"work_item_status":{"value":"OPEN"},
				"current_status_operator":{"value":[{"key":"dev"}]}}}}`), nil, nil
		}))
		got, err := client.GetBugSnapshot(t.Context(), "project", "42")
		if tc.retry {
			if err != nil || calls != 2 || got.StatusKey != "OPEN" || len(got.CurrentStatusOperators) != 1 || got.CurrentStatusOperators[0].UserKey != "dev" {
				t.Fatalf("snapshot fallback = %+v, %v, calls = %d", got, err, calls)
			}
		} else if calls != 1 || err == nil || !strings.Contains(err.Error(), tc.message) {
			t.Fatalf("snapshot err = %v, calls = %d", err, calls)
		}
	}
}

func TestSnapshotWithoutStoryRelationKeepsOperators(t *testing.T) {
	calls := 0
	client := New("", runnerFunc(func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		calls++
		if calls == 1 {
			return []byte(`{"error":{"message":"_field_linked_story not found"}}`), nil, nil
		}
		want := []string{"workitem", "get", "--project-key", "project", "--work-item-id", "42",
			"--work-item-type-key", "issue", "--fields", "current_status_operator", "--format", "json", "--envelope"}
		if !slices.Equal(args, want) {
			t.Fatalf("unexpected fallback %q", args)
		}
		return []byte(`{"data":{"work_item_attribute":{"work_item_status":{"key":"OPEN"}},
			"role_members":{"operator":{"members":[{"key":"dev"}]}},
			"work_item_fields":[{"key":"current_status_operator","value":null}]}}`), nil, nil
	}))
	got, err := client.GetBugSnapshot(t.Context(), "project", "42")
	if err != nil || calls != 2 || got.StatusKey != "OPEN" || len(got.RoleOperators) != 1 || got.RoleOperators[0].UserKey != "dev" {
		t.Fatalf("fallback = %+v, %v, calls = %d", got, err, calls)
	}
}

func TestMissingIdentityAndStatusAreErrors(t *testing.T) {
	client := New("", runnerFunc(func(context.Context, string, ...string) ([]byte, []byte, error) {
		return []byte(`{"data":{"name_en":"Unknown"}}`), nil, nil
	}))
	if _, err := client.CurrentUser(t.Context()); err == nil {
		t.Fatal("accepted current user without key or email")
	}
	if _, err := client.GetBugSnapshot(t.Context(), "project", "42"); err == nil {
		t.Fatal("accepted snapshot without work item status")
	}
}
