package transport

import (
	"context"
	"net/url"
	"strconv"
)

// Claude Projects (undocumented web endpoints, live-verified
// 2026-12-22): one fixed project per account holds the agent
// header (system + slimmed tools) as knowledge, so every new
// chat inside it inherits the header without resending it.

type Project struct {
	UUID           string `json:"uuid"`
	Name           string `json:"name"`
	PromptTemplate string `json:"prompt_template"`
}

type ProjectDoc struct {
	UUID     string `json:"uuid"`
	FileName string `json:"file_name"`
	Content  string `json:"content"`
}

func (c *Client) ListProjects(ctx context.Context, org string) ([]Project, error) {
	var out []Project
	for offset := 0; offset < 300; offset += 30 {
		path := "/api/organizations/" + url.PathEscape(org) +
			"/projects_v2?limit=30&offset=" + strconv.Itoa(offset)
		var data struct {
			Data       []Project `json:"data"`
			Pagination struct {
				HasMore bool `json:"has_more"`
			} `json:"pagination"`
		}
		if err := c.getJSON(ctx, path, &data); err != nil {
			return out, err
		}
		out = append(out, data.Data...)
		if !data.Pagination.HasMore {
			break
		}
	}
	return out, nil
}

func (c *Client) CreateProject(ctx context.Context, org, name string) (Project, error) {
	var out Project
	err := c.postJSON(ctx, "/api/organizations/"+url.PathEscape(org)+"/projects",
		map[string]any{"name": name, "description": "Agent gateway home", "is_private": true}, &out)
	return out, err
}

func (c *Client) GetProject(ctx context.Context, org, proj string) (Project, error) {
	var out Project
	err := c.getJSON(ctx, "/api/organizations/"+url.PathEscape(org)+
		"/projects/"+url.PathEscape(proj), &out)
	return out, err
}

// SetProjectInstructions PUTs prompt_template (partial update).
func (c *Client) SetProjectInstructions(ctx context.Context, org, proj, text string) error {
	resp, err := c.do(ctx, "PUT", "/api/organizations/"+url.PathEscape(org)+
		"/projects/"+url.PathEscape(proj), "application/json",
		map[string]any{"prompt_template": text})
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func (c *Client) ListProjectDocs(ctx context.Context, org, proj string) ([]ProjectDoc, error) {
	var out []ProjectDoc
	err := c.getJSON(ctx, "/api/organizations/"+url.PathEscape(org)+
		"/projects/"+url.PathEscape(proj)+"/docs", &out)
	return out, err
}

func (c *Client) CreateProjectDoc(ctx context.Context, org, proj, name, content string) (ProjectDoc, error) {
	var out ProjectDoc
	err := c.postJSON(ctx, "/api/organizations/"+url.PathEscape(org)+
		"/projects/"+url.PathEscape(proj)+"/docs",
		map[string]any{"file_name": name, "content": content}, &out)
	return out, err
}

func (c *Client) DeleteProjectDoc(ctx context.Context, org, proj, doc string) error {
	resp, err := c.do(ctx, "DELETE", "/api/organizations/"+url.PathEscape(org)+
		"/projects/"+url.PathEscape(proj)+"/docs/"+url.PathEscape(doc),
		"application/json", nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}
