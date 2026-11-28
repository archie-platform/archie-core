package artefacts

import (
	"context"
	"encoding/hex"
	"fmt"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/judgement"
)

// ClassCeiling resolves the autonomy level of an action class name (for
// example "connector:action:target_kind:environment") when judging an artefact
// against its consumers (R57).
type ClassCeiling func(ctx context.Context, actionClass string) (judgement.Level, bool, error)

// PolicyJudge judges publishing an artefact version against hard rules and the
// ceilings of the action classes its declared consumers can start (R57).
type PolicyJudge struct {
	HardRules []judgement.HardRule
	Ceiling   ClassCeiling
}

// JudgePublish evaluates hard rules on the concrete "publish artefact" action
// and lowers the autonomy level to the most consequential consumer action
// class.
func (j *PolicyJudge) JudgePublish(ctx context.Context, req PublishCheck) (PublishVerdict, error) {
	action := judgement.Action{
		Connector: "archie",
		Name:      "artefact.publish",
		Target:    connectors.Target{Kind: req.Artefact.Kind, ID: req.Artefact.Name},
		Input:     req.Body,
		Digest:    hex.EncodeToString(req.Digest),
	}
	for _, rule := range j.HardRules {
		if rule == nil {
			continue
		}
		if by, reason, refused := rule.Refuses(ctx, action); refused {
			return PublishVerdict{
				DecisionID: uuid.New(),
				Level:      judgement.Never,
				Reason:     fmt.Sprintf("refused by %s: %s", by, reason),
			}, nil
		}
	}
	level := judgement.ActQuietly
	reason := ""
	if j.Ceiling != nil {
		for _, c := range req.Consumers {
			for _, cls := range c.ActionClasses {
				cl, ok, err := j.Ceiling(ctx, cls)
				if err != nil {
					return PublishVerdict{}, fmt.Errorf("check consumer ceiling %q: %w", cls, err)
				}
				if ok && cl > level {
					level = cl
					reason = fmt.Sprintf("consumer %s can run action class %q (%s)", c.ConsumerID, cls, cl)
				}
			}
		}
	}
	return PublishVerdict{DecisionID: uuid.New(), Level: level, Reason: reason}, nil
}
