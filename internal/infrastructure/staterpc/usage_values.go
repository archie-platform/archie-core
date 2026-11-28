package staterpc

import (
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/archie-platform/archie-core/internal/contracts/state/v1"
	"github.com/archie-platform/archie-core/internal/domain/usage"
)

func usageProto(r usage.Record) *pb.UsageRecord {
	return &pb.UsageRecord{
		Source: string(r.Source), TaskId: r.TaskID, Attempt: int64(r.Attempt),
		Workflow: r.Workflow, Step: r.Step, Alias: r.Alias, Provider: r.Provider, Model: r.Model,
		Identity:    r.Identity,
		InputTokens: r.InputTokens, OutputTokens: r.OutputTokens, CachedTokens: r.CachedTokens,
		At: timestamppb.New(r.At),
	}
}

func usageValue(r *pb.UsageRecord) usage.Record {
	return usage.Record{
		Source: usage.Source(r.GetSource()), TaskID: r.GetTaskId(), Attempt: int(r.GetAttempt()),
		Workflow: r.GetWorkflow(), Step: r.GetStep(), Alias: r.GetAlias(), Provider: r.GetProvider(), Model: r.GetModel(),
		Identity:    r.GetIdentity(),
		InputTokens: r.GetInputTokens(), OutputTokens: r.GetOutputTokens(), CachedTokens: r.GetCachedTokens(),
		At: r.GetAt().AsTime(),
	}
}

func usageTotalProto(t usage.TotalRow) *pb.UsageTotalRow {
	return &pb.UsageTotalRow{
		Day: t.Day, Source: string(t.Source), Provider: t.Provider, Model: t.Model,
		Identity: t.Identity, Calls: t.Calls, InputTokens: t.InputTokens,
		OutputTokens: t.OutputTokens, CachedTokens: t.CachedTokens,
	}
}

func usageTotalValue(r *pb.UsageTotalRow) usage.TotalRow {
	if r == nil {
		return usage.TotalRow{}
	}
	return usage.TotalRow{
		Day: r.GetDay(), Source: usage.Source(r.GetSource()), Provider: r.GetProvider(), Model: r.GetModel(),
		Identity: r.GetIdentity(), Calls: r.GetCalls(), InputTokens: r.GetInputTokens(),
		OutputTokens: r.GetOutputTokens(), CachedTokens: r.GetCachedTokens(),
	}
}
