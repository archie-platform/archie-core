package connectors

import "github.com/archie-platform/archie-core/modules/connectors/internal/catalogue"

func catalogueSetting(s catalogue.Setting) Setting {
	out := Setting{
		Key: s.Key, Label: s.Label, Description: s.Description, Secret: s.Secret, Required: s.Required,
		Type: s.Type, Options: s.Options, Example: s.Example, Default: s.Default,
	}
	if s.Items != nil {
		item := catalogueSettingItem(*s.Items)
		out.Items = &item
	}
	for _, field := range s.Fields {
		out.Fields = append(out.Fields, catalogueSetting(field))
	}
	return out
}

func catalogueSettingItem(s catalogue.SettingItem) SettingItem {
	out := SettingItem{Type: s.Type, Options: s.Options}
	if s.Items != nil {
		item := catalogueSettingItem(*s.Items)
		out.Items = &item
	}
	for _, field := range s.Fields {
		out.Fields = append(out.Fields, catalogueSetting(field))
	}
	return out
}
