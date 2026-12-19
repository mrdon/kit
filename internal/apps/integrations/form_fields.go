package integrations

import (
	"github.com/mrdon/kit/internal/models"
)

// splitFormFields returns (primary, advanced) slices built from a spec's
// Fields, preserving declaration order within each group. On update (a
// non-nil existing integration) non-secret fields prefill from the live
// row; secret fields are omitted entirely — one-time-use credentials
// like Gmail app passwords can't meaningfully be prefilled and asking
// the user to re-enter them on every edit is hostile. Changing a secret
// requires deleting the integration and reconfiguring.
func splitFormFields(spec TypeSpec, defCtx DefaultContext, existing *models.Integration) (primary, advanced []formField) {
	primary = make([]formField, 0, len(spec.Fields))
	for _, f := range spec.Fields {
		if existing != nil && f.IsSecret() && !spec.ReenterSecrets {
			continue
		}
		t := f.InputType
		if t == "" {
			if f.IsSecret() {
				t = "password"
			} else {
				t = "text"
			}
		}
		label := f.Label
		if label == "" {
			label = f.Name
		}
		def := ""
		if !f.IsSecret() {
			if existing != nil {
				def = existingValue(existing, f)
			}
			if def == "" {
				def = fieldDefault(f, defCtx)
			}
		}
		ff := formField{
			Name:      f.Name,
			Label:     label,
			InputType: t,
			Required:  f.Required,
			Help:      f.Help,
			Default:   def,
			Textarea:  t == "textarea",
		}
		if f.Advanced {
			advanced = append(advanced, ff)
		} else {
			primary = append(primary, ff)
		}
	}
	return primary, advanced
}

// fieldDefault resolves a non-secret field's default via DefaultBuilder
// (preferred — context-aware) or the static Default string.
func fieldDefault(f FieldSpec, dc DefaultContext) string {
	if f.DefaultBuilder != nil {
		return f.DefaultBuilder(dc)
	}
	return f.Default
}

// existingValue returns the stored value of field f on integ, routed by
// FieldSpec.Target. Returns empty string when the field isn't set.
func existingValue(integ *models.Integration, f FieldSpec) string {
	switch f.effectiveTarget() {
	case TargetUsername:
		return integ.Username
	case TargetConfig:
		if integ.Config == nil {
			return ""
		}
		if v, ok := integ.Config[f.Name]; ok {
			if s, ok := v.(string); ok {
				return s
			}
		}
		return ""
	default:
		// Tokens never prefill.
		return ""
	}
}

func displayFieldLabel(f FieldSpec) string {
	if f.Label != "" {
		return f.Label
	}
	return f.Name
}
