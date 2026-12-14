package meegle

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

type UserInfo struct {
	UserKey   string `json:"userKey"`
	Name      string `json:"name"`
	Email     string `json:"email"`
	AvatarURL string `json:"avatarUrl"`
}

type BugSnapshot struct {
	StatusKey              string
	StatusName             string
	Reporter               UserInfo
	RoleOperators          []UserInfo
	CurrentStatusOperators []UserInfo
	LinkedStoryID          string
	LinkedStoryName        string
}

func (c *Client) CurrentUser(ctx context.Context) (UserInfo, error) {
	data, err := c.envelope(ctx, "user", "me", "--format", "json", "--envelope")
	if err != nil {
		return UserInfo{}, err
	}
	var user map[string]any
	if err := decodeData(data, &user); err != nil {
		return UserInfo{}, fmt.Errorf("decode Meegle current user: %w", err)
	}
	info := userInfo(user)
	if info.UserKey == "" && info.Email == "" {
		return UserInfo{}, errors.New("Meegle current user has no user key or email")
	}
	return info, nil
}

func (c *Client) GetBugSnapshot(ctx context.Context, projectKey, workItemID string) (BugSnapshot, error) {
	data, err := c.readIssue(ctx, "workitem", "get", projectKey, workItemID, "--fields", "current_status_operator,_field_linked_story")
	if err != nil && strings.Contains(err.Error(), "_field_linked_story") && missingStoryField(err) {
		// Spaces without the optional story relation still expose the status and assignees.
		data, err = c.readIssue(ctx, "workitem", "get", projectKey, workItemID, "--fields", "current_status_operator")
	}
	if err != nil {
		return BugSnapshot{}, err
	}
	item, err := decodeWorkItem(data)
	if err != nil {
		return BugSnapshot{}, fmt.Errorf("decode Meegle bug snapshot: %w", err)
	}
	return item.snapshot()
}

// Work item, user, comment and option IDs can exceed the precision of a float64.
func decodeData(data json.RawMessage, dest any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	return decoder.Decode(dest)
}

func firstText(obj map[string]any, keys ...string) string {
	for _, key := range keys {
		if text := scalarText(obj[key]); text != "" {
			return text
		}
	}
	return ""
}

func userInfo(obj map[string]any) UserInfo {
	return UserInfo{
		UserKey:   firstText(obj, "user_key", "key"),
		Name:      firstText(obj, "name_cn", "name_en", "name"),
		Email:     scalarText(obj["email"]),
		AvatarURL: scalarText(obj["avatar_url"]),
	}
}

func users(value any) []UserInfo {
	values, ok := value.([]any)
	if !ok {
		values = []any{value}
	}
	result := []UserInfo{}
	for _, v := range values {
		obj, _ := v.(map[string]any)
		user := userInfo(obj)
		if obj == nil {
			user.UserKey = scalarText(v)
		}
		if user != (UserInfo{}) {
			result = append(result, user)
		}
	}
	return result
}

func roleUsers(roles any, key string) []UserInfo {
	if byKey, ok := roles.(map[string]any); ok {
		return roleMembers(byKey[key])
	}
	groups, _ := roles.([]any)
	result := []UserInfo{}
	for _, group := range groups {
		g, _ := group.(map[string]any)
		role, _ := g["role"].(map[string]any)
		if cmp.Or(firstText(g, "role_key", "role"), scalarText(role["key"]), scalarText(g["key"])) != key {
			continue
		}
		result = append(result, roleMembers(g)...)
	}
	return result
}

func roleMembers(value any) []UserInfo {
	if group, ok := value.(map[string]any); ok {
		for _, key := range []string{"members", "users", "owners", "role_members", "value"} {
			if members, present := group[key]; present {
				return users(members)
			}
		}
	}
	return users(value)
}

type workItemField struct {
	Key, Name, Type string
	Value           any
}

type workItemData struct {
	Attribute     map[string]any  `json:"work_item_attribute"`
	Roles         any             `json:"role_members"`
	Fields        []workItemField `json:"-"`
	NextPageToken string          `json:"next_page_token"`
}

func decodeWorkItem(data json.RawMessage) (workItemData, error) {
	var raw struct {
		workItemData
		Fields any `json:"work_item_fields"`
	}
	if err := decodeData(data, &raw); err != nil {
		return workItemData{}, err
	}
	item := raw.workItemData
	if item.Roles == nil {
		item.Roles = item.Attribute["role_members"]
	}
	addField := func(key string, obj map[string]any) {
		item.Fields = append(item.Fields, workItemField{
			Key: key, Name: firstText(obj, "name", "field_name"),
			Type: firstText(obj, "type", "field_type", "field_type_key"), Value: obj["value"],
		})
	}
	switch fields := raw.Fields.(type) {
	case []any:
		for _, entry := range fields {
			obj, ok := entry.(map[string]any)
			if !ok {
				return workItemData{}, errors.New("invalid Meegle work item field")
			}
			addField(firstText(obj, "key", "field_key"), obj)
		}
	case map[string]any:
		// Keyed responses have no intrinsic order.
		for _, key := range slices.Sorted(maps.Keys(fields)) {
			obj, ok := fields[key].(map[string]any)
			if !ok && fields[key] != nil {
				return workItemData{}, errors.New("invalid Meegle work item field")
			}
			addField(key, obj)
		}
	case nil:
	default:
		return workItemData{}, errors.New("invalid Meegle work item fields")
	}
	return item, nil
}

func (item workItemData) value(key string) any {
	for _, field := range item.Fields {
		if field.Key == key {
			return field.Value
		}
	}
	return nil
}

func (item workItemData) status() (key, name string, err error) {
	key, name = bugStatus(item.Attribute["work_item_status"])
	if key == "" && name == "" {
		key, name = bugStatus(item.value("work_item_status"))
	}
	if key == "" && name == "" {
		return "", "", errors.New("Meegle work item has no status")
	}
	return key, name, nil
}

func (item workItemData) snapshot() (BugSnapshot, error) {
	key, name, err := item.status()
	if err != nil {
		return BugSnapshot{}, err
	}
	snapshot := BugSnapshot{
		StatusKey: key, StatusName: name,
		RoleOperators:          roleUsers(item.Roles, "operator"),
		CurrentStatusOperators: users(item.value("current_status_operator")),
	}
	if reporters := roleUsers(item.Roles, "reporter"); len(reporters) > 0 {
		snapshot.Reporter = reporters[0]
	}
	snapshot.LinkedStoryID, snapshot.LinkedStoryName = linkedStory(item.value("_field_linked_story"))
	return snapshot, nil
}
