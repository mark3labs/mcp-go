package client

import (
	"context"
	"fmt"
	"iter"

	"github.com/mark3labs/mcp-go/mcp"
)

// IterTools returns an iterator that lazily fetches pages of tools from the
// server. Each iteration starts from the cursor in the original request.
// Pages are fetched on demand as the iterator is consumed; breaking out of the
// loop stops further requests.
//
// If an error occurs while fetching a page, the iterator yields a single
// (zero-value, error) pair and then stops.
//
// Example:
//
//	for tool, err := range client.IterTools(ctx, mcp.ListToolsRequest{}) {
//	    if err != nil {
//	        return err
//	    }
//	    fmt.Println(tool.Name)
//	}
func (c *Client) IterTools(
	ctx context.Context,
	request mcp.ListToolsRequest,
) iter.Seq2[mcp.Tool, error] {
	return func(yield func(mcp.Tool, error) bool) {
		request := request
		seen := startCursors(request.Params.Cursor)
		var next *mcp.Cursor
		for {
			if err := ctx.Err(); err != nil {
				yield(mcp.Tool{}, err)
				return
			}
			result, newNext, err := c.listToolsPage(ctx, request, next)
			if err != nil {
				yield(mcp.Tool{}, err)
				return
			}
			for _, tool := range result.Tools {
				if !yield(tool, nil) {
					return
				}
			}
			if newNext == nil {
				return
			}
			if err := noteListCursor(seen, *newNext); err != nil {
				yield(mcp.Tool{}, err)
				return
			}
			next = newNext
		}
	}
}

// IterSkills returns an iterator that lazily fetches pages of skills from
// the server. Each iteration starts from the cursor in the original request.
// Pages are fetched on demand as the iterator is consumed; breaking out of
// the loop stops further requests. Invalid individual entries are omitted
// by [Client.ListSkillsByPage].
//
// If an error occurs while fetching a page, the iterator yields a single
// (zero-value, error) pair and then stops.
func (c *Client) IterSkills(
	ctx context.Context,
	request mcp.ListSkillsRequest,
) iter.Seq2[mcp.Skill, error] {
	return func(yield func(mcp.Skill, error) bool) {
		request := request
		seen := startCursors(request.Params.Cursor)
		var next *mcp.Cursor
		for {
			if err := ctx.Err(); err != nil {
				yield(mcp.Skill{}, err)
				return
			}
			result, newNext, err := listPage[mcp.ListSkillsResult](ctx, c, request.PaginatedRequest, next, request.Header, string(mcp.MethodSkillsList))
			if err != nil {
				yield(mcp.Skill{}, err)
				return
			}
			for _, skill := range result.Skills {
				if !yield(skill, nil) {
					return
				}
			}
			if newNext == nil {
				return
			}
			if err := noteListCursor(seen, *newNext); err != nil {
				yield(mcp.Skill{}, err)
				return
			}
			next = newNext
		}
	}
}

// IterResources returns an iterator that lazily fetches pages of resources
// from the server. Each iteration starts from the cursor in the original
// request. Pages are fetched on demand as the iterator is consumed; breaking
// out of the loop stops further requests.
//
// If an error occurs while fetching a page, the iterator yields a single
// (zero-value, error) pair and then stops.
func (c *Client) IterResources(
	ctx context.Context,
	request mcp.ListResourcesRequest,
) iter.Seq2[mcp.Resource, error] {
	return func(yield func(mcp.Resource, error) bool) {
		request := request
		seen := startCursors(request.Params.Cursor)
		var next *mcp.Cursor
		for {
			if err := ctx.Err(); err != nil {
				yield(mcp.Resource{}, err)
				return
			}
			result, newNext, err := listPage[mcp.ListResourcesResult](ctx, c, request.PaginatedRequest, next, request.Header, string(mcp.MethodResourcesList))
			if err != nil {
				yield(mcp.Resource{}, err)
				return
			}
			for _, resource := range result.Resources {
				if !yield(resource, nil) {
					return
				}
			}
			if newNext == nil {
				return
			}
			if err := noteListCursor(seen, *newNext); err != nil {
				yield(mcp.Resource{}, err)
				return
			}
			next = newNext
		}
	}
}

// IterResourceTemplates returns an iterator that lazily fetches pages of
// resource templates from the server. Each iteration starts from the cursor in
// the original request. Pages are fetched on demand as the iterator is
// consumed; breaking out of the loop stops further requests.
//
// If an error occurs while fetching a page, the iterator yields a single
// (zero-value, error) pair and then stops.
func (c *Client) IterResourceTemplates(
	ctx context.Context,
	request mcp.ListResourceTemplatesRequest,
) iter.Seq2[mcp.ResourceTemplate, error] {
	return func(yield func(mcp.ResourceTemplate, error) bool) {
		request := request
		seen := startCursors(request.Params.Cursor)
		var next *mcp.Cursor
		for {
			if err := ctx.Err(); err != nil {
				yield(mcp.ResourceTemplate{}, err)
				return
			}
			result, newNext, err := listPage[mcp.ListResourceTemplatesResult](ctx, c, request.PaginatedRequest, next, request.Header, string(mcp.MethodResourcesTemplatesList))
			if err != nil {
				yield(mcp.ResourceTemplate{}, err)
				return
			}
			for _, template := range result.ResourceTemplates {
				if !yield(template, nil) {
					return
				}
			}
			if newNext == nil {
				return
			}
			if err := noteListCursor(seen, *newNext); err != nil {
				yield(mcp.ResourceTemplate{}, err)
				return
			}
			next = newNext
		}
	}
}

// IterPrompts returns an iterator that lazily fetches pages of prompts from
// the server. Each iteration starts from the cursor in the original request.
// Pages are fetched on demand as the iterator is consumed; breaking out of the
// loop stops further requests.
//
// If an error occurs while fetching a page, the iterator yields a single
// (zero-value, error) pair and then stops.
func (c *Client) IterPrompts(
	ctx context.Context,
	request mcp.ListPromptsRequest,
) iter.Seq2[mcp.Prompt, error] {
	return func(yield func(mcp.Prompt, error) bool) {
		request := request
		seen := startCursors(request.Params.Cursor)
		var next *mcp.Cursor
		for {
			if err := ctx.Err(); err != nil {
				yield(mcp.Prompt{}, err)
				return
			}
			result, newNext, err := listPage[mcp.ListPromptsResult](ctx, c, request.PaginatedRequest, next, request.Header, string(mcp.MethodPromptsList))
			if err != nil {
				yield(mcp.Prompt{}, err)
				return
			}
			for _, prompt := range result.Prompts {
				if !yield(prompt, nil) {
					return
				}
			}
			if newNext == nil {
				return
			}
			if err := noteListCursor(seen, *newNext); err != nil {
				yield(mcp.Prompt{}, err)
				return
			}
			next = newNext
		}
	}
}

// IterTasks returns an iterator that lazily fetches pages of tasks from
// the server. Each iteration starts from the cursor in the original request.
// Pages are fetched on demand as the iterator is consumed; breaking out of the
// loop stops further requests.
//
// If an error occurs while fetching a page, the iterator yields a single
// (zero-value, error) pair and then stops.
func (c *Client) IterTasks(
	ctx context.Context,
	request mcp.ListTasksRequest,
) iter.Seq2[mcp.Task, error] {
	return func(yield func(mcp.Task, error) bool) {
		var next *mcp.Cursor
		seen := startCursors(request.Params.Cursor)
		for {
			if err := ctx.Err(); err != nil {
				yield(mcp.Task{}, err)
				return
			}
			result, newNext, err := listPage[mcp.ListTasksResult](ctx, c, request.PaginatedRequest, next, request.Header, string(mcp.MethodTasksList))
			if err != nil {
				yield(mcp.Task{}, err)
				return
			}
			for _, task := range result.Tasks {
				if !yield(task, nil) {
					return
				}
			}
			if newNext == nil {
				return
			}
			if _, duplicate := seen[*newNext]; duplicate {
				yield(mcp.Task{}, fmt.Errorf("%w: %q", ErrRepeatedTaskListCursor, *newNext))
				return
			}
			seen[*newNext] = struct{}{}
			next = newNext
		}
	}
}
