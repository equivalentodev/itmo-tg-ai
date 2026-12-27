package mcpserver

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const ToolMaterials = "search_materials"
const ResourceMaterials = "materials://catalog"

//go:embed materials/*.md
var corpus embed.FS

type Material struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Excerpt string `json:"excerpt,omitempty"`
}

type MaterialsOut struct {
	Matches []Material `json:"matches"`
}

type materialQuery struct {
	Query string `json:"query" jsonschema:"Тема или термины для поиска по учебным материалам"`
	Limit int    `json:"limit,omitempty" jsonschema:"Сколько документов вернуть, по умолчанию 5"`
}

func registerMaterials(srv *mcp.Server) error {
	schema, err := inputSchema[materialQuery](func(s *jsonschema.Schema) {
		s.Properties["query"].MinLength = jsonschema.Ptr(1)
		s.Properties["query"].MaxLength = jsonschema.Ptr(160)
		s.Properties["query"].Pattern = `\S`
		s.Properties["limit"].Minimum = jsonschema.Ptr(1.0)
		s.Properties["limit"].Maximum = jsonschema.Ptr(5.0)
	})
	if err != nil {
		return err
	}
	docs, err := loadMaterials()
	if err != nil {
		return err
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name: ToolMaterials, Title: "Учебные материалы",
		Description: "Поиск фрагментов локальных документов. Ответ основывай на найденных фрагментах и указывай их id.",
		InputSchema: schema, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, q materialQuery) (*mcp.CallToolResult, MaterialsOut, error) {
		return nil, MaterialsOut{Matches: searchMaterials(docs, q)}, nil
	})
	catalog := make([]Material, 0, len(docs))
	for _, doc := range docs {
		catalog = append(catalog, Material{ID: doc.ID, Title: doc.Title})
	}
	data, err := json.Marshal(catalog)
	if err != nil {
		return err
	}
	srv.AddResource(&mcp.Resource{
		URI: ResourceMaterials, Name: "materials-catalog", Title: "Каталог учебных материалов", MIMEType: "application/json",
	}, func(_ context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{
			{URI: ResourceMaterials, MIMEType: "application/json", Text: string(data)},
		}}, nil
	})
	return nil
}

func loadMaterials() ([]Material, error) {
	entries, err := corpus.ReadDir("materials")
	if err != nil {
		return nil, err
	}
	docs := make([]Material, 0, len(entries))
	for _, entry := range entries {
		raw, err := corpus.ReadFile("materials/" + entry.Name())
		if err != nil {
			return nil, err
		}
		title, body, ok := strings.Cut(string(raw), "\n")
		if !ok || !strings.HasPrefix(title, "# ") {
			return nil, fmt.Errorf("неверный формат учебного материала %s", entry.Name())
		}
		docs = append(docs, Material{
			ID: "material:" + strings.TrimSuffix(entry.Name(), ".md"), Title: strings.TrimPrefix(title, "# "),
			Excerpt: string([]rune(strings.TrimSpace(body))[:min(600, len([]rune(strings.TrimSpace(body))))]),
		})
	}
	return docs, nil
}

func searchMaterials(docs []Material, q materialQuery) []Material {
	tokenize := func(s string) []string {
		return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	}
	terms := tokenize(q.Query)
	type ranked struct {
		doc   Material
		score int
	}
	var candidates []ranked
	for _, doc := range docs {
		words := tokenize(doc.Title + " " + doc.Excerpt)
		score := 0
		for _, term := range terms {
			if len([]rune(term)) < 3 && term != "go" {
				continue
			}
			for _, word := range words {
				if word == term || (len([]rune(term)) >= 5 && (strings.HasPrefix(word, term) || strings.HasPrefix(term, word))) {
					score++
					break
				}
			}
		}
		if score > 0 {
			candidates = append(candidates, ranked{doc, score})
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].score > candidates[j].score })
	limit := q.Limit
	if limit == 0 {
		limit = 5
	}
	result := make([]Material, 0, min(limit, len(candidates)))
	for _, item := range candidates[:min(limit, len(candidates))] {
		result = append(result, item.doc)
	}
	return result
}
