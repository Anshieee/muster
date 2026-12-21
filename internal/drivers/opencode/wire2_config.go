package opencode

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
)

// The 2.x configuration, catalog and tool-server translation table (muster
// #701, docs/adr/575).
//
// This file is the config part of the seam the launch part started
// (wire2_session.go): it registers the 1.x routes this part's call sites ask in
// and reshapes the 2.x answers back into the 1.x shapes they decode, so the call
// sites in agents.go, operatortoolservers.go and catalog.go keep the shapes they
// were written against. It registers its OWN routes, so no other part edits this
// file, and no key here is registered twice (registerWire2Route panics at
// package init on a duplicate).
//
// The model catalog is NOT a route swap, and this file registers no
// `/config/providers` route on purpose: ADR 575 measured that 2.x has no route
// that lists a provider the configuration defines, and the catalog needs three
// sources — the configuration document (for a configured provider), and the
// provider and model routes (for the rest). A seam route is one request and one
// answer; a three-source read is fetchCatalog's job, in catalog.go, which reads
// `/api/config` through the `/config` route below and the two raw routes
// directly.
//
// `GET /agent` is deliberately NOT registered here. The permission part (#697)
// owns that route on 2.x — it also needs it to read an agent's permissions — and
// registering it again would panic at package init and duplicate the symbols
// that part declares. The `/agent` reads this driver makes (agents.go) are
// served over the seam by that part.

func init() {
	// GET /config is both the configured model (readConfiguredModel) and the
	// configuration document the catalog reads for a provider it defines. 2.x
	// moved the 1.x directory query to `?location=` (ADR 575), and the answer is a
	// list of directory and document entries, not one object: the document
	// entry's `info` is the 1.x shape.
	registerWire2Route("GET", "/config", wire2Route{
		toRequest:    wire2LocationRequest,
		fromResponse: wire2ConfigRoute,
	})
	// GET /mcp: 2.x answers an array of {name, status:{status}} where 1.x
	// answered one object keyed by server name, and its directory is `?location=`
	// too (ADR 575 lists /config, /agent and /mcp together).
	registerWire2Route("GET", "/mcp", wire2Route{
		toRequest:    wire2LocationRequest,
		fromResponse: wire2MCPRoute,
	})
	// The two raw 2.x catalog routes the merge reads: they have no 1.x spelling,
	// so they are registered under their own names, unwrapping `{data:...}` and
	// leaving the body otherwise untouched for catalog.go to parse.
	registerWire2Route("GET", "/api/provider", wire2Route{
		toRequest:    wire2IdentityRequest,
		fromResponse: wire2UnwrapRoute,
	})
	registerWire2Route("GET", "/api/model", wire2Route{
		toRequest:    wire2IdentityRequest,
		fromResponse: wire2UnwrapRoute,
	})
}

// wire2IdentityRequest sends a path that is already a 2.x one unchanged (the raw
// catalog routes, whose 1.x name is their 2.x name).
func wire2IdentityRequest(method, path string, body any) (string, any) {
	return path, body
}

// wire2UnwrapRoute strips the `{data:...}` wrapper and hands the body back for
// the caller to parse: the raw catalog routes have no 1.x shape to build.
func wire2UnwrapRoute(path string, raw []byte) ([]byte, error) {
	return wire2Unwrap(raw), nil
}

// wire2LocationRequest is the toRequest of the routes 2.x serves with the
// directory as `?location=` where 1.x sent `?directory=`, under `/api`: GET
// /config and /mcp (ADR 575 lists /agent with them, but that route belongs to
// the permission part, #697). A read with no directory (the catalog's broad read)
// keeps its path without a location.
func wire2LocationRequest(method, path string, body any) (string, any) {
	p, q := splitPath(path)
	if dir := q.Get("directory"); dir != "" {
		q.Del("directory")
		q.Set("location", dir)
	}
	return "/api" + p + querySuffix(q), body
}

// wire2ConfigRoute maps the 2.x configuration answer — a list of
// `{type:"directory", ...}` and `{type:"document", info}` entries — to the 1.x
// configuration object, by returning the document entry's `info`. A body that is
// not such a list is handed back untouched, so the caller reads it as "could not
// tell"; a list with no document entry becomes an empty object, which is a
// document that names nothing (a readable "none configured").
func wire2ConfigRoute(path string, raw []byte) ([]byte, error) {
	body := wire2Unwrap(raw)
	var list []map[string]json.RawMessage
	if err := json.Unmarshal(body, &list); err != nil {
		return body, nil
	}
	for _, e := range list {
		var typ string
		_ = json.Unmarshal(e["type"], &typ)
		if typ != "document" {
			continue
		}
		if info, ok := e["info"]; ok {
			return info, nil
		}
		return []byte("{}"), nil
	}
	return []byte("{}"), nil
}

// wire2ConfigDocument is the subset of a 2.x configuration document's `info`
// this driver reads: the providers the configuration defines.
type wire2ConfigDocument struct {
	Providers json.RawMessage `json:"providers"`
}

// wire2ConfigProviders reads the `providers` a 2.x configuration document names,
// as provider id to the set of model ids it lists. ok is false when the document
// is not an object this driver can read (so the source is unknown, never empty);
// a document that names no providers is (nil, true).
func wire2ConfigProviders(doc []byte) (map[string]map[string]bool, bool) {
	if len(doc) == 0 {
		return nil, false
	}
	var d wire2ConfigDocument
	if err := json.Unmarshal(doc, &d); err != nil {
		return nil, false
	}
	if len(d.Providers) == 0 {
		return nil, true
	}
	return wire2ProviderSet(d.Providers)
}

// wire2MCPRoute maps the 2.x tool-server answer — an array of
// `{name, status:{status}}` — to the 1.x map keyed by server name, which
// checkToolServers decodes as `map[string]{status}`. A body that is not such an
// array (already a map, say) is handed back untouched.
func wire2MCPRoute(path string, raw []byte) ([]byte, error) {
	body := wire2Unwrap(raw)
	var list []struct {
		Name   string `json:"name"`
		Status struct {
			Status string `json:"status"`
		} `json:"status"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return body, nil
	}
	out := make(map[string]map[string]any, len(list))
	for _, e := range list {
		if e.Name == "" {
			continue
		}
		out[e.Name] = map[string]any{"status": e.Status.Status}
	}
	return json.Marshal(out)
}

// wire2ProviderSet reads a 2.x list of providers as provider id to its model
// ids. Two spellings are accepted, because the non-empty shape was not measured
// (ADR 575 recorded only that `/api/provider` returned `[]` for a configured
// provider): an array of `{id, models}` entries, and an object keyed by provider
// id whose value is `{models}` or a bare list of models. ok is false when
// neither parses, which the caller reads as this source being unknown.
func wire2ProviderSet(raw []byte) (map[string]map[string]bool, bool) {
	out := map[string]map[string]bool{}
	if len(raw) == 0 {
		return out, true
	}
	// An array of provider entries.
	var arr []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &arr); err == nil {
		for _, e := range arr {
			id, _ := wire2String(e["id"])
			if id == "" {
				continue
			}
			out[id] = wire2ModelSet(e["models"])
		}
		return out, true
	}
	// An object keyed by provider id: the value is a provider object.
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, false
	}
	for id, v := range obj {
		var pm map[string]json.RawMessage
		if err := json.Unmarshal(v, &pm); err == nil {
			if models, ok := pm["models"]; ok {
				out[id] = wire2ModelSet(models)
				continue
			}
		}
		// The value may be a bare list of model ids.
		out[id] = wire2ModelSet(v)
	}
	return out, true
}

// wire2ModelSet reads a provider's models as a set of model ids. It accepts the
// same spellings wireProviders does on 1.x (an object keyed by model id) and,
// defensively, an array of ids or of `{id}` objects — the 2.x shape was not
// measured down to this level.
func wire2ModelSet(raw json.RawMessage) map[string]bool {
	out := map[string]bool{}
	if len(raw) == 0 {
		return out
	}
	var byID map[string]json.RawMessage
	if err := json.Unmarshal(raw, &byID); err == nil {
		for id := range byID {
			out[id] = true
		}
		return out
	}
	var ids []json.RawMessage
	if err := json.Unmarshal(raw, &ids); err != nil {
		return out
	}
	for _, e := range ids {
		if id, ok := wire2String(e); ok && id != "" {
			out[id] = true
			continue
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(e, &obj); err == nil {
			if id, ok := wire2String(obj["id"]); ok && id != "" {
				out[id] = true
			}
		}
	}
	return out
}

// wire2ModelList reads the 2.x `/api/model` answer as provider id to model ids.
// Measured only as `[]`; a non-empty shape is read defensively from an element
// that names the provider (providerID, or a provider/model single string), and a
// body that yields no providers is returned as unknown so it can never turn a
// listing into a false "empty".
func wire2ModelList(raw []byte) (map[string]map[string]bool, bool) {
	var arr []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil, false
	}
	out := map[string]map[string]bool{}
	for _, e := range arr {
		provider, id := "", ""
		if p, ok := wire2String(e["providerID"]); ok {
			provider = p
		}
		if p, ok := wire2String(e["provider"]); ok && provider == "" {
			provider = p
		}
		if m, ok := wire2String(e["id"]); ok {
			id = m
		}
		if id2, ok := wire2String(e["modelID"]); ok && id == "" {
			id = id2
		}
		// A single "provider/model" id carries both.
		if provider == "" {
			if slash := strings.IndexByte(id, '/'); slash > 0 {
				provider, id = id[:slash], id[slash+1:]
			}
		}
		if provider == "" || id == "" {
			continue
		}
		if out[provider] == nil {
			out[provider] = map[string]bool{}
		}
		out[provider][id] = true
	}
	return out, true
}

// wire2String decodes a JSON string, ok false for anything else (a number, an
// object, absent).
func wire2String(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// fetchCatalogWire2 is the 2.x catalog read (muster #701): the merge of the
// three sources ADR 575 names, in place of the one 1.x `/config/providers`
// request. A source that answers is merged; a source that cannot be read — a
// non-transport failure, or a body in a shape this driver does not know — is
// remembered as unknown, and only a read where EVERY source answered and none
// listed a model is catalogEmpty. A transport failure is unreachable and handed
// up: the create would fail on it anyway.
//
// The configured document is read through the `/config` seam route (the same one
// readConfiguredModel uses); the provider and model routes are the raw 2.x
// routes, read directly because they have no 1.x spelling.
func (d *Driver) fetchCatalogWire2(ctx context.Context, srv *server) (catalogAnswer, catalogRead, error) {
	providers := map[string]map[string]bool{}
	unknown := false

	// The configuration document: where 2.x names a provider the configuration
	// defines (ADR 575; readConfiguredModel reads the same document's `model`).
	var doc json.RawMessage
	if err := d.do(ctx, srv, "GET", "/config", nil, &doc); err != nil {
		if isUnreachable(err) {
			return catalogAnswer{}, catalogUnknown, err
		}
		unknown = true
	} else if ps, ok := wire2ConfigProviders(doc); ok {
		mergeProviders(providers, ps)
	} else {
		unknown = true
	}

	// The provider route: every provider the runtime itself lists.
	var provRaw json.RawMessage
	if err := d.do(ctx, srv, "GET", "/api/provider", nil, &provRaw); err != nil {
		if isUnreachable(err) {
			return catalogAnswer{}, catalogUnknown, err
		}
		unknown = true
	} else if ps, ok := wire2ProviderSet(provRaw); ok {
		mergeProviders(providers, ps)
	} else {
		unknown = true
	}

	// The model route.
	var modelRaw json.RawMessage
	if err := d.do(ctx, srv, "GET", "/api/model", nil, &modelRaw); err != nil {
		if isUnreachable(err) {
			return catalogAnswer{}, catalogUnknown, err
		}
		unknown = true
	} else if ps, ok := wire2ModelList(modelRaw); ok {
		mergeProviders(providers, ps)
	} else {
		unknown = true
	}

	ans, read := catalogFromProviders(providers, unknown)
	return ans, read, nil
}

// mergeProviders adds each provider and model of src into dst.
func mergeProviders(dst, src map[string]map[string]bool) {
	for provider, models := range src {
		if dst[provider] == nil {
			dst[provider] = map[string]bool{}
		}
		for id := range models {
			dst[provider][id] = true
		}
	}
}

// catalogFromProviders flattens a merged provider map into the answer the
// catalog check reads, and decides what the read came to. Any listed id means
// catalogListed; with none, a source that could not be read at all means
// catalogUnknown (fail-open, "could not tell"), and every source read and empty
// means catalogEmpty (a positive "no provider here is usable").
//
// The defaults stay empty on 2.x: ADR 575 did not measure where a 2.x server
// reports a provider's own default model, so this driver does not name one. An
// unpinned create under a policy that allows only some models is then refused
// (checkUnpinnedDefault), which is the repo's fail-closed posture for that
// policy — pin a model, and it is judged against this catalog.
func catalogFromProviders(providers map[string]map[string]bool, unknown bool) (catalogAnswer, catalogRead) {
	var ans catalogAnswer
	for provider, models := range providers {
		for id := range models {
			ans.ids = append(ans.ids, provider+"/"+id)
		}
	}
	sort.Strings(ans.ids)
	switch {
	case len(ans.ids) > 0:
		return ans, catalogListed
	case unknown:
		return ans, catalogUnknown
	default:
		return ans, catalogEmpty
	}
}
