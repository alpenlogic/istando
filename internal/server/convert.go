package server

import (
	"istando.dev/internal/api"
	"istando.dev/internal/registry"
	"istando.dev/internal/validate"
)

func toWrite(w api.Write) registry.Write {
	out := registry.Write{GroupID: w.GroupID, ArtifactID: w.ArtifactID, Version: w.Version, Kind: w.Kind,
		Summary: w.Summary, Tags: w.Tags, Metadata: w.Metadata, ContentType: w.ContentType}
	if w.Body != "" {
		out.Body = []byte(w.Body)
	}
	for _, r := range w.Related {
		out.Related = append(out.Related, validate.Related{Ref: r.Ref, Relation: r.Relation})
	}
	return out
}

func fromWritten(w *registry.Written) *api.Written {
	return &api.Written{Coord: w.Coord, Rev: w.Rev, MAC: w.MAC, Warnings: fromIssues(w.Warnings)}
}

func fromIssues(is []validate.Issue) []api.Issue {
	var out []api.Issue
	for _, i := range is {
		out = append(out, api.Issue{Layer: i.Layer, Rule: i.Rule, Path: i.Path, Line: i.Line, Offset: i.Offset,
			Scanner: i.Scanner, Message: i.Msg, Warning: i.Warning})
	}
	return out
}

func fromError(e *registry.Error) *api.Error {
	out := &api.Error{Code: string(e.Code), Message: e.Msg, Issues: fromIssues(e.Issues)}
	if n := e.NeedsUser; n != nil {
		out.NeedsUser = &api.NeedsUser{Action: n.Action, Coord: n.Coord, Rev: n.Rev, MAC: n.MAC, Tags: n.Tags,
			Confirmers: n.Confirmers, Command: n.Command}
	}
	return out
}

func fromEntry(e *registry.Entry) *api.Entry {
	out := &api.Entry{Coord: e.Coord, ResolvedFrom: e.ResolvedFrom, Name: e.Name, Aliases: e.Aliases, Kind: e.Kind, State: e.State, Status: e.Status,
		StatusReason: e.StatusReason, ReplacedBy: e.ReplacedBy, Shared: e.Shared, Summary: e.Summary, Tags: e.Tags,
		Metadata: e.Metadata, ContentType: e.ContentType, Body: string(e.Body), Rev: e.Rev, MAC: e.MAC,
		Author: e.Author, Promoter: e.Promoter, ReleasedAt: e.ReleasedAt, PurgedBy: e.PurgedBy, PurgedAt: e.PurgedAt,
		Truncated: e.Truncated, Problems: fromIssues(e.Problems)}
	for _, n := range e.Neighbors {
		out.Neighbors = append(out.Neighbors, api.Neighbor(n))
	}
	return out
}
