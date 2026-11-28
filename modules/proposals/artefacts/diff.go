package artefacts

import (
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/google/uuid"
)

// ChangeKind classifies one difference between two artefact bodies.
type ChangeKind string

const (
	ChangeAdded   ChangeKind = "added"
	ChangeRemoved ChangeKind = "removed"
	ChangeChanged ChangeKind = "changed"
)

// FieldChange is one difference at a JSON path between two versions.
type FieldChange struct {
	Path   string         `json:"path"`
	Kind   ChangeKind     `json:"kind"`
	Before jsontext.Value `json:"before,omitzero"`
	After  jsontext.Value `json:"after,omitzero"`
}

// Diff compares two bodies of an artefact: two published versions, or a
// version against the current draft when ToVersion is 0 and a draft exists.
type Diff struct {
	ArtefactID  uuid.UUID      `json:"artefact_id"`
	FromVersion int            `json:"from_version"`
	ToVersion   int            `json:"to_version"`
	ToDraft     bool           `json:"to_draft,omitzero"`
	FromBody    jsontext.Value `json:"from_body"`
	ToBody      jsontext.Value `json:"to_body"`
	Changes     []FieldChange  `json:"changes"`
}

// Diff returns the field-level difference between fromVersion and toVersion.
// A fromVersion of 0 compares against an empty JSON object. A toVersion of 0
// compares against the live draft when one exists, otherwise against the latest
// published version.
func (s *Store) Diff(ctx context.Context, orgID string, id uuid.UUID, fromVersion, toVersion int) (Diff, error) {
	fromBody := jsontext.Value(`{}`)
	if fromVersion > 0 {
		v, err := s.Version(ctx, orgID, id, fromVersion)
		if err != nil {
			return Diff{}, err
		}
		fromBody = v.Body
	}
	var toBody jsontext.Value
	toDraft := false
	if toVersion == 0 {
		d, err := s.Draft(ctx, orgID, id)
		switch {
		case err == nil:
			toBody, toDraft = d.Body, true
		case errors.Is(err, ErrNoDraft):
			v, verr := s.Version(ctx, orgID, id, 0)
			if verr != nil {
				return Diff{}, verr
			}
			toBody, toVersion = v.Body, v.Version
		default:
			return Diff{}, err
		}
	} else {
		v, err := s.Version(ctx, orgID, id, toVersion)
		if err != nil {
			return Diff{}, err
		}
		toBody = v.Body
	}
	changes, err := diffBodies(fromBody, toBody)
	if err != nil {
		return Diff{}, err
	}
	return Diff{
		ArtefactID:  id,
		FromVersion: fromVersion,
		ToVersion:   toVersion,
		ToDraft:     toDraft,
		FromBody:    fromBody,
		ToBody:      toBody,
		Changes:     changes,
	}, nil
}

// canonicalDigest returns body in deterministic JSON form and its SHA-256
// digest.
func canonicalDigest(body jsontext.Value) (jsontext.Value, []byte, error) {
	var parsed any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, nil, fmt.Errorf("parse body JSON: %w", err)
	}
	raw, err := json.Marshal(parsed, json.Deterministic(true))
	if err != nil {
		return nil, nil, fmt.Errorf("canonicalise body JSON: %w", err)
	}
	sum := sha256.Sum256(raw)
	return jsontext.Value(raw), sum[:], nil
}

func diffBodies(fromRaw, toRaw jsontext.Value) ([]FieldChange, error) {
	var fromVal, toVal any
	if err := json.Unmarshal(fromRaw, &fromVal); err != nil {
		return nil, fmt.Errorf("parse from body: %w", err)
	}
	if err := json.Unmarshal(toRaw, &toVal); err != nil {
		return nil, fmt.Errorf("parse to body: %w", err)
	}
	var changes []FieldChange
	if err := diffValues("", fromVal, toVal, &changes); err != nil {
		return nil, err
	}
	if changes == nil {
		changes = []FieldChange{}
	}
	return changes, nil
}

func diffValues(prefix string, fromVal, toVal any, out *[]FieldChange) error {
	if reflect.DeepEqual(fromVal, toVal) {
		return nil
	}
	fromMap, fromIsMap := fromVal.(map[string]any)
	toMap, toIsMap := toVal.(map[string]any)
	if fromIsMap && toIsMap {
		return diffMaps(prefix, fromMap, toMap, out)
	}
	before, err := marshalJSON(fromVal)
	if err != nil {
		return err
	}
	after, err := marshalJSON(toVal)
	if err != nil {
		return err
	}
	*out = append(*out, FieldChange{Path: prefix, Kind: ChangeChanged, Before: before, After: after})
	return nil
}

func diffMaps(prefix string, fromMap, toMap map[string]any, out *[]FieldChange) error {
	keys := make([]string, 0, len(fromMap)+len(toMap))
	seen := make(map[string]struct{}, len(fromMap)+len(toMap))
	for k := range fromMap {
		seen[k] = struct{}{}
		keys = append(keys, k)
	}
	for k := range toMap {
		if _, ok := seen[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		fv, inFrom := fromMap[k]
		tv, inTo := toMap[k]
		switch {
		case !inFrom:
			after, err := marshalJSON(tv)
			if err != nil {
				return err
			}
			*out = append(*out, FieldChange{Path: path, Kind: ChangeAdded, After: after})
		case !inTo:
			before, err := marshalJSON(fv)
			if err != nil {
				return err
			}
			*out = append(*out, FieldChange{Path: path, Kind: ChangeRemoved, Before: before})
		default:
			if err := diffValues(path, fv, tv, out); err != nil {
				return err
			}
		}
	}
	return nil
}

func marshalJSON(v any) (jsontext.Value, error) {
	raw, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("encode diff value: %w", err)
	}
	return jsontext.Value(raw), nil
}
