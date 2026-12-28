package mcp

import (
	"context"
	"errors"
	"fmt"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"tiramisu/internal/libraryview"
)

// SeriesActions is the part of the Library page's view the series tools use.
type SeriesActions interface {
	Series(key string) (*libraryview.SeriesDetail, bool, error)
	FindMissing(key string) (*libraryview.SeriesAction, error)
	ReplaceRelease(ctx context.Context, key string) (*libraryview.SeriesAction, error)
	RemoveSeries(ctx context.Context, key string) (*libraryview.SeriesAction, error)
}

var errNoSeries = errors.New("series actions are not available on this node")

type ShowInput struct {
	Show string `json:"show" jsonschema:"the show's folder under tv/, as list_library prints it in fuse_path (tv/<folder>/Season.NN/...), e.g. Tires (2024)"`
}

type RemoveShowInput struct {
	Show    string `json:"show" jsonschema:"the show's folder, as for find_missing_episodes"`
	Confirm bool   `json:"confirm,omitempty" jsonschema:"false (default) only previews; true removes every episode and blacklists the show"`
}

type RemoveShowOutput struct {
	Preview  bool                      `json:"preview"`
	Show     string                    `json:"show"`
	Episodes int                       `json:"episodes"`
	Result   *libraryview.SeriesAction `json:"result,omitempty"`
}

func (s *server) registerSeries(srv *sdk.Server) {
	sdk.AddTool(srv, &sdk.Tool{
		Name: "find_missing_episodes",
		Description: "Search a show of the library now, only the seasons with episodes missing between those on disk or already aired after the last one, with the TV sync's own rules " +
			"(blacklist, language, seeders, Release Selection score, size floor, upgrade threshold). Runs in the background: started=false means it waits for the TV sync in progress.",
	}, s.findMissing)
	sdk.AddTool(srv, &sdk.Tool{
		Name: "replace_show_releases",
		Description: "Blacklist the show's current releases (by hash: the show stays wanted) and search every season again. Nothing is removed first: " +
			"an episode is swapped only when a new release lands. The blacklisted releases stay out for good.",
	}, s.replaceShow)
	sdk.AddTool(srv, &sdk.Tool{
		Name:        "remove_show",
		Description: "Remove every episode of a show and blacklist it, so the TV sync does not add it back. confirm=false (default) previews how many episodes would go.",
	}, s.removeShow)
}

func (s *server) series() (SeriesActions, error) {
	if s.deps.Series == nil {
		return nil, errNoSeries
	}
	return s.deps.Series, nil
}

func (s *server) findMissing(_ context.Context, _ *sdk.CallToolRequest, in ShowInput) (*sdk.CallToolResult, *libraryview.SeriesAction, error) {
	sa, err := s.series()
	if err != nil {
		return errResult(err), nil, nil
	}
	act, err := sa.FindMissing(in.Show)
	if err != nil {
		return errResult(err), nil, nil
	}
	return nil, act, nil
}

func (s *server) replaceShow(ctx context.Context, _ *sdk.CallToolRequest, in ShowInput) (*sdk.CallToolResult, *libraryview.SeriesAction, error) {
	sa, err := s.series()
	if err != nil {
		return errResult(err), nil, nil
	}
	act, err := sa.ReplaceRelease(ctx, in.Show)
	if err != nil {
		return errResult(err), nil, nil
	}
	return nil, act, nil
}

func (s *server) removeShow(ctx context.Context, _ *sdk.CallToolRequest, in RemoveShowInput) (*sdk.CallToolResult, RemoveShowOutput, error) {
	out := RemoveShowOutput{Show: in.Show}
	sa, err := s.series()
	if err != nil {
		return errResult(err), out, nil
	}
	d, ok, err := sa.Series(in.Show)
	switch {
	case err != nil:
		return errResult(err), out, nil
	case !ok:
		return errResult(fmt.Errorf("%w: %q", libraryview.ErrUnknownShow, in.Show)), out, nil
	}
	out.Episodes = d.OnDisk
	if !in.Confirm {
		out.Preview = true
		return nil, out, nil
	}
	act, err := sa.RemoveSeries(ctx, in.Show)
	out.Result = act
	if err != nil {
		return errResult(err), out, nil
	}
	return nil, out, nil
}
