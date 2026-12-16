package connectors

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Setting is one value an operator enters for an extension to run. The
// extension declares it, and the dashboard renders it.
type Setting struct {
	Key         string       `json:"key"`
	Label       string       `json:"label"`
	Description string       `json:"description,omitempty"`
	Secret      bool         `json:"secret,omitempty"`
	Required    bool         `json:"required,omitempty"`
	Type        string       `json:"type,omitempty"`
	Options     []string     `json:"options,omitempty"`
	Items       *SettingItem `json:"items,omitempty"`
	Fields      []Setting    `json:"fields,omitempty"`
	// Example is a sample value the dashboard shows beside the field.
	Example string `json:"example,omitempty"`
	// Default is the value a blank field takes, so the common case installs
	// without the operator typing it. A secret setting has none.
	Default string `json:"default,omitempty"`
}

// SettingItem describes one item in a typed list. It has no key or label;
// object-item fields carry those declarations instead.
type SettingItem struct {
	Type    string       `json:"type"`
	Options []string     `json:"options,omitempty"`
	Items   *SettingItem `json:"items,omitempty"`
	Fields  []Setting    `json:"fields,omitempty"`
}

func (s SettingItem) asSetting() Setting {
	return Setting{Type: s.Type, Options: s.Options, Items: s.Items, Fields: s.Fields}
}

// Setting types. The empty type is a string.
const (
	SettingString   = "string"
	SettingNumber   = "number"
	SettingBoolean  = "boolean"
	SettingDuration = "duration"
	SettingList     = "list"
	SettingObject   = "object"
	SettingSelect   = "select"
	SettingText     = "text"
)

// kind returns the setting's type with the default applied.
func (s Setting) kind() string {
	if s.Type == "" {
		return SettingString
	}
	return s.Type
}

var settingKey = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// validateSettingsSchema checks what an extension declared, so a broken schema
// is reported when it starts rather than when a value is edited.
func validateSettingsSchema(settings []Setting) error {
	seen := make(map[string]bool, len(settings))
	for _, s := range settings {
		if err := validateSetting(s, false); err != nil {
			return err
		}
		if seen[s.Key] {
			return fmt.Errorf("setting %q is declared twice", s.Key)
		}
		seen[s.Key] = true
	}
	return nil
}

func validateSetting(s Setting, nested bool) error {
	switch {
	case !settingKey.MatchString(s.Key):
		return fmt.Errorf("setting %q must be lower-case letters, digits and underscores", s.Key)
	case strings.TrimSpace(s.Label) == "":
		return fmt.Errorf("setting %q needs a label", s.Key)
	case !nested && s.Secret != strings.HasSuffix(s.Key, "_ref"):
		return fmt.Errorf("setting %q: a secret setting's key ends in _ref, and only a secret's does", s.Key)
	case nested && s.Secret:
		return fmt.Errorf("setting %q: secrets are supported only at the root setting level", s.Key)
	}
	return s.validateTypeAt(nested)
}

func (s Setting) validateTypeAt(nested bool) error {
	if err := s.validateKind(); err != nil {
		return err
	}
	if s.Secret && s.kind() != SettingString {
		return fmt.Errorf("setting %q: a secret setting is a string", s.Key)
	}
	if s.Required && s.kind() == SettingBoolean {
		return fmt.Errorf("setting %q: a boolean cannot be required, false counts as filled", s.Key)
	}
	if s.Default != "" {
		if s.Secret {
			return fmt.Errorf("setting %q: a secret setting has no default, since a package is public", s.Key)
		}
		if _, err := typedValue(s, s.Default); err != nil {
			return fmt.Errorf("setting %q default: %w", s.Key, err)
		}
	}
	if err := s.validateOptions(); err != nil {
		return err
	}
	return s.validateShape(nested)
}

func (s Setting) validateKind() error {
	switch s.kind() {
	case SettingString, SettingNumber, SettingBoolean, SettingDuration, SettingList, SettingSelect, SettingText, SettingObject:
		return nil
	default:
		return fmt.Errorf("setting %q: unknown type %q", s.Key, s.Type)
	}
}

func (s Setting) validateOptions() error {
	if s.kind() == SettingSelect {
		if len(s.Options) == 0 {
			return fmt.Errorf("setting %q: a select setting needs options", s.Key)
		}
		return nil
	}
	if len(s.Options) > 0 {
		return fmt.Errorf("setting %q: options belong to a select setting", s.Key)
	}
	return nil
}

func (s Setting) validateShape(nested bool) error {
	switch s.kind() {
	case SettingList:
		if len(s.Fields) > 0 {
			return fmt.Errorf("setting %q: fields belong to an object setting", s.Key)
		}
		if s.Items == nil {
			if nested {
				return fmt.Errorf("setting %q: a nested list needs an items schema", s.Key)
			}
			return nil
		}
		return validateItem(s.Items, s.Key)
	case SettingObject:
		if s.Items != nil {
			return fmt.Errorf("setting %q: items belong to a list setting", s.Key)
		}
		return s.validateFields()
	default:
		if s.Items != nil {
			return fmt.Errorf("setting %q: items belong to a list setting", s.Key)
		}
		if len(s.Fields) > 0 {
			return fmt.Errorf("setting %q: fields belong to an object setting", s.Key)
		}
		return nil
	}
}

func (s Setting) validateFields() error {
	if len(s.Fields) == 0 {
		return fmt.Errorf("setting %q: an object setting needs fields", s.Key)
	}
	seen := make(map[string]bool, len(s.Fields))
	for _, field := range s.Fields {
		if err := validateSetting(field, true); err != nil {
			return err
		}
		if seen[field.Key] {
			return fmt.Errorf("setting %q: field %q is declared twice", s.Key, field.Key)
		}
		seen[field.Key] = true
	}
	return nil
}

func validateItem(item *SettingItem, parent string) error {
	if item.Type == "" {
		return fmt.Errorf("setting %q: an items schema needs a type", parent)
	}
	if err := item.asSetting().validateTypeAt(true); err != nil {
		return fmt.Errorf("setting %q items: %w", parent, err)
	}
	return nil
}

// checkSettings checks values against the schema the extension declared and
// returns them trimmed, with empty values dropped.
func checkSettings(schema []Setting, values map[string]string) (map[string]string, error) {
	declared := make(map[string]Setting, len(schema))
	for _, s := range schema {
		declared[s.Key] = s
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		s, ok := declared[key]
		if !ok {
			return nil, fmt.Errorf("setting %q is not declared by the extension", key)
		}
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		checked, err := typedValue(s, value)
		if err != nil {
			return nil, err
		}
		out[key] = checked
	}
	for _, s := range schema {
		if out[s.Key] == "" && s.Default != "" {
			out[s.Key] = s.Default
		}
	}
	for _, s := range schema {
		if s.Required && out[s.Key] == "" {
			return nil, fmt.Errorf("%s is required", s.Label)
		}
	}
	return out, nil
}

// typedValue checks a non-empty value against the setting's type and returns
// its normalised form.
func typedValue(s Setting, value string) (string, error) {
	if s.Secret {
		if err := checkSecretRef(s.Label, value); err != nil {
			return "", err
		}
	}
	switch s.kind() {
	case SettingNumber:
		return checkNumber(s.Label, value)
	case SettingBoolean:
		return checkBoolean(s.Label, value)
	case SettingDuration:
		return checkDuration(s.Label, value)
	case SettingList:
		if s.Items == nil {
			return checkList(s.Label, value)
		}
		return checkJSONSetting(s, value)
	case SettingObject:
		return checkJSONSetting(s, value)
	case SettingSelect:
		return checkSelect(s, value)
	}
	return value, nil
}

func checkJSONSetting(s Setting, value string) (string, error) {
	var decoded any
	if err := json.Unmarshal([]byte(value), &decoded); err != nil {
		return "", fmt.Errorf("%s must be valid JSON: %w", s.Label, err)
	}
	if err := validateJSONSetting(s, decoded); err != nil {
		return "", err
	}
	compact := jsontext.Value(value)
	if err := compact.Compact(); err != nil {
		return "", fmt.Errorf("%s: compact JSON: %w", s.Label, err)
	}
	return string(compact), nil
}

func validateJSONSetting(s Setting, value any) error {
	switch s.kind() {
	case SettingList:
		return validateJSONList(s, value)
	case SettingObject:
		return validateJSONObject(s, value)
	case SettingString, SettingText, SettingSelect, SettingDuration:
		return validateJSONText(s, value)
	case SettingNumber:
		return validateJSONNumber(s, value)
	case SettingBoolean:
		return validateJSONBoolean(s, value)
	default:
		return nil
	}
}

func validateJSONList(s Setting, value any) error {
	items, ok := value.([]any)
	if !ok {
		return fmt.Errorf("%s must be a list", s.Label)
	}
	if s.Items == nil {
		return fmt.Errorf("%s has no item schema", s.Label)
	}
	if s.Required && len(items) == 0 {
		return fmt.Errorf("%s is required", s.Label)
	}
	for i, item := range items {
		if err := validateJSONSetting(s.Items.asSetting(), item); err != nil {
			return fmt.Errorf("%s item %d: %w", s.Label, i, err)
		}
	}
	return nil
}

func validateJSONObject(s Setting, value any) error {
	fields, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("%s must be an object", s.Label)
	}
	declared := make(map[string]Setting, len(s.Fields))
	for _, field := range s.Fields {
		declared[field.Key] = field
	}
	for key := range fields {
		if _, ok := declared[key]; !ok {
			return fmt.Errorf("%s has undeclared property %q", s.Label, key)
		}
	}
	for _, field := range s.Fields {
		child, exists := fields[field.Key]
		if !exists {
			if field.Required {
				return fmt.Errorf("%s is required", field.Label)
			}
			continue
		}
		if err := validateJSONSetting(field, child); err != nil {
			return err
		}
	}
	return nil
}

func validateJSONText(s Setting, value any) error {
	text, ok := value.(string)
	if !ok {
		return fmt.Errorf("%s must be a string", s.Label)
	}
	if s.Required && strings.TrimSpace(text) == "" {
		return fmt.Errorf("%s is required", s.Label)
	}
	if s.kind() == SettingSelect && !slices.Contains(s.Options, text) {
		return fmt.Errorf("%s must be one of %s", s.Label, strings.Join(s.Options, ", "))
	}
	if s.kind() == SettingDuration {
		_, err := checkDuration(s.Label, text)
		return err
	}
	return nil
}

func validateJSONNumber(s Setting, value any) error {
	number, ok := value.(float64)
	if !ok {
		return fmt.Errorf("%s must be a number", s.Label)
	}
	_, err := checkNumber(s.Label, strconv.FormatFloat(number, 'g', -1, 64))
	return err
}

func validateJSONBoolean(s Setting, value any) error {
	if _, ok := value.(bool); !ok {
		return fmt.Errorf("%s must be true or false", s.Label)
	}
	return nil
}

func checkSecretRef(label, value string) error {
	engine, ref, found := strings.Cut(value, ":")
	if !found || engine == "" || ref == "" {
		return fmt.Errorf("%s must be a secret reference (engine:key)", label)
	}
	return nil
}

func checkNumber(label, value string) (string, error) {
	if _, err := strconv.ParseFloat(value, 64); err != nil {
		return "", fmt.Errorf("%s must be a number", label)
	}
	return value, nil
}

func checkBoolean(label, value string) (string, error) {
	if value != "true" && value != "false" {
		return "", fmt.Errorf("%s must be true or false", label)
	}
	return value, nil
}

func checkDuration(label, value string) (string, error) {
	if d, err := time.ParseDuration(value); err != nil || d <= 0 {
		return "", fmt.Errorf("%s must be a duration such as 30s", label)
	}
	return value, nil
}

func checkList(label, value string) (string, error) {
	items := strings.Split(value, ",")
	for i, item := range items {
		items[i] = strings.TrimSpace(item)
		if items[i] == "" {
			return "", fmt.Errorf("%s must be a comma-separated list without empty items", label)
		}
	}
	return strings.Join(items, ","), nil
}

func checkSelect(s Setting, value string) (string, error) {
	if !slices.Contains(s.Options, value) {
		return "", fmt.Errorf("%s must be one of %s", s.Label, strings.Join(s.Options, ", "))
	}
	return value, nil
}
