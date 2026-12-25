package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"

	"github.com/google/jsonschema-go/jsonschema"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Instructions is the server-level guidance sent to a client at initialize.
// It is the only place an agent is told how the pieces fit together before it
// starts calling tools, so it covers the two things that are not obvious from
// any single tool schema: what an edit id and edit password are, and that the
// password is shown exactly once.
const Instructions = `Sitebin publishes files as a live website. Drop files, get a URL.

Call create_site with your files to publish a site; the result carries the
public view_url, an edit_id, and — once, and never again — an edit_password.
Every other tool addresses a site by its edit_id.

Files travel as tool arguments, which suits pages, styles and scripts. For
anything larger than a few hundred KB — images, video, a whole build — call
open_upload and send the files with your own HTTP client, if you can make HTTP
requests (curl, or code execution with network access).

Authentication: if the connection carries an account API token, sites you
create belong to that account, list_sites shows them, and you do not need an
edit_password for any of them. A connection signed in through OAuth works the
same way, within the permissions it was granted. Without either you must pass
the edit_password returned at creation, and instances that require accounts
will refuse to create sites at all.

Sites are public to anyone with the URL. Do not publish secrets, credentials or
personal data, and do not create pages that imitate another organization's
sign-in or payment flow.`

// MaxRequestBytes is the most the transport reads of one request body.
//
// It must sit ABOVE the content limit, or the content limit is unreachable
// and callers get a bare 413 instead of the message that tells them to call
// open_upload. A request carrying MaxContentBytes of files is larger than
// that on the wire — base64 inflates by a third, and JSON string escaping can
// add more — so the transport is given twice the room and acts only as a
// backstop. The SDK's own default is 4 MiB, which is below our content cap and
// would have made this a silent trap. Exported because the HTTP layer peeks at
// the same bodies before the SDK does, and must read exactly as far.
const MaxRequestBytes = 2 * MaxContentBytes

// Info identifies this Sitebin instance to MCP clients.
type Info struct {
	// Name is the server name reported at initialize. Clients show it to the
	// user, so it should name the instance, not the software.
	Name string
	// Version is Sitebin's version string.
	Version string
}

// NewHandler returns the http.Handler serving the MCP endpoint.
//
// The transport is stateless: every request is authenticated on its own and the
// server keeps no session state. That is a deliberate choice for a hosted
// instance — there is nothing to lose across a restart, nothing to replicate
// between processes, and a request's authority is exactly the credential that
// request carried, never one an earlier request established. It also matches
// the sessionless direction of the MCP spec (SEP-2567). The cost is that
// server-initiated messages are unavailable, which a tools-only server has no
// use for.
func NewHandler(ops Ops, info Info) http.Handler {
	getServer := func(r *http.Request) *sdk.Server {
		return newServer(ops, info, ops.Authenticate(r))
	}
	return sdk.NewStreamableHTTPHandler(getServer, &sdk.StreamableHTTPOptions{
		Stateless: true,

		// See MaxRequestBytes: above the content limit, as a backstop.
		MaxRequestBodyBytes: MaxRequestBytes,

		// The SDK's DNS-rebinding guard refuses any request whose Host is not
		// a loopback name whenever the listener it arrived on is loopback.
		// That describes every normal Sitebin deployment: Caddy terminates
		// the public origin and proxies to the backend over 127.0.0.1 while
		// preserving the real Host, so the guard would 403 every genuine
		// request. It is aimed at a developer's localhost MCP server being
		// reached by a browser through DNS rebinding — a threat model in
		// which the loopback bind IS the security boundary. Here it is an
		// implementation detail behind a proxy.
		DisableLocalhostProtection: true,

		// What that guard was really protecting against — a web page driving
		// this endpoint from the user's browser — is handled properly instead.
		// CrossOriginProtection rejects cross-site *browser* requests on their
		// fetch metadata, and passes anything that sends none, which is every
		// real MCP client. Unlike fromOwnBrowser in the JSON API, this one is
		// a genuine boundary: it only ever refuses, and it refuses exactly the
		// population that cannot forge the headers.
		CrossOriginProtection: &http.CrossOriginProtection{},
	})
}

// addTool registers one tool from the catalog table: its title and hints
// come from its row, and so does the scope checked before its handler runs.
// The check stays inside the tool even though the HTTP layer already answers
// a missing scope with a 403, because that answer depends on parsing the
// request and this one does not.
//
// What a write tool hands back to a connection that may not read is cut down
// here too, result and refusal alike, so no tool can forget it (writeonly.go).
//
// A tool with no row, or a write tool whose result cannot be cut down, is a
// programming error, and panicking makes the first test that builds a server
// say so.
func addTool[In, Out any](s *sdk.Server, auth Auth, t *sdk.Tool, h sdk.ToolHandlerFor[In, Out]) {
	spec, ok := catalog[t.Name]
	if !ok {
		panic("mcp: tool " + t.Name + " has no row in the catalog")
	}
	t.Title = spec.title
	hints := spec.annotations
	hints.Title = spec.title
	t.Annotations = &hints
	if t.OutputSchema == nil {
		// Never a typed nil: the SDK would take it for a schema.
		if schema := openOutputSchema[Out](t.Name); schema != nil {
			t.OutputSchema = schema
		}
	}
	var none Out
	if _, ok := any(none).(writerResult); !ok && spec.scope != ScopeRead {
		panic("mcp: write tool " + t.Name + " returns a result that does not say what a connection without the read scope is shown")
	}
	sdk.AddTool(s, t, func(ctx context.Context, req *sdk.CallToolRequest, in In) (*sdk.CallToolResult, Out, error) {
		if err := authorize(auth, spec.scope); err != nil {
			return nil, none, err
		}
		if auth.CanRead() {
			return h(ctx, req, in)
		}
		_, res, err := h(ctx, req, in)
		if err != nil {
			return nil, none, refusalForWriter(err)
		}
		return nil, any(res).(writerResult).forWriter(in).(Out), nil
	})
}

// newServer builds the tool catalog bound to one caller's identity. Every
// handler closes over auth, so no tool can be called with an authority other
// than the one its request carried.
func newServer(ops Ops, info Info, auth Auth) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{
		Name:    info.Name,
		Version: info.Version,
	}, &sdk.ServerOptions{Instructions: Instructions})

	addTool(s, auth, &sdk.Tool{
		Name: "create_site",
		Description: "Publish files as a new website and return its public URL. " +
			"The returned edit_password is shown once and cannot be recovered — " +
			"record it, unless this connection uses an account API token, in which " +
			"case the token manages the site instead.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in createArgs) (*sdk.CallToolResult, *SiteResult, error) {
		files, err := DecodeFiles(in.Files)
		if err != nil {
			return nil, nil, err
		}
		return out(ops.CreateSite(ctx, auth, CreateInput{
			Files:    files,
			Settings: in.Settings,
			Domains:  in.Domains,
		}))
	})

	addTool(s, auth, &sdk.Tool{
		Name:        "list_sites",
		Description: "List the sites the connected account owns, and those other accounts shared with it (role \"admin\"). Requires an account: an account API token, or a connection signed in through OAuth.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, _ noArgs) (*sdk.CallToolResult, *listResult, error) {
		sites, err := ops.ListSites(ctx, auth)
		if err != nil {
			return nil, nil, err
		}
		return nil, &listResult{Sites: sites}, nil
	})

	addTool(s, auth, &sdk.Tool{
		Name:        "get_site",
		Description: "Read a site's settings, usage and file list.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in siteArgs) (*sdk.CallToolResult, *SiteResult, error) {
		return out(ops.GetSite(ctx, auth, in.ref()))
	})

	addTool(s, auth, &sdk.Tool{
		Name: "update_site",
		Description: "Change a site's settings, including its name — a private label the owner sees in the account's " +
			"site list — and its tags, private labels for grouping (the list replaces the current tags; an empty " +
			"list removes them all). Any field you omit is left alone. Setting name to an empty string removes it; setting " +
			"expires_at to an empty string clears the expiry, where the site's plan allows it. An admin of a shared site cannot change its expiry.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in updateArgs) (*sdk.CallToolResult, *SiteResult, error) {
		return out(ops.UpdateSite(ctx, auth, in.ref(), in.Settings))
	})

	addTool(s, auth, &sdk.Tool{
		Name:        "list_files",
		Description: "List the files in a site with their sizes.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in siteArgs) (*sdk.CallToolResult, *filesResult, error) {
		files, err := ops.ListFiles(ctx, auth, in.ref())
		if err != nil {
			return nil, nil, err
		}
		return nil, &filesResult{Files: files}, nil
	})

	addTool(s, auth, &sdk.Tool{
		Name:        "read_file",
		Description: "Read one file from a site. Text files come back as text, binary files as base64.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in pathArgs) (*sdk.CallToolResult, *File, error) {
		f, err := ops.ReadFile(ctx, auth, in.ref(), in.Path)
		if err != nil {
			return nil, nil, err
		}
		return nil, &f, nil
	})

	addTool(s, auth, &sdk.Tool{
		Name: "write_files",
		Description: "Add or overwrite files in a site. With replace set, the site ends up containing " +
			"exactly the files you pass; the old files are removed only once every new one is written. " +
			"For files larger than a few hundred KB, use open_upload instead. On a container site only a " +
			"change to sitebin-container-compose.yaml restarts the project: new app code runs from the next " +
			"restart, and replace also deletes what the app wrote into its data folders.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in writeArgs) (*sdk.CallToolResult, *SiteResult, error) {
		files, err := DecodeFiles(in.Files)
		if err != nil {
			return nil, nil, err
		}
		if len(files) == 0 && !in.Replace {
			return nil, nil, fmt.Errorf("no files to write: pass at least one file, or set replace to empty the site")
		}
		return out(ops.WriteFiles(ctx, auth, in.ref(), files, in.Replace))
	})

	addTool(s, auth, &sdk.Tool{
		Name:        "delete_file",
		Description: "Delete one file from a site, or a folder that cannot be read because the site's app took its permissions away, with everything in it.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in pathArgs) (*sdk.CallToolResult, *SiteResult, error) {
		return out(ops.DeleteFile(ctx, auth, in.ref(), in.Path))
	})

	addTool(s, auth, &sdk.Tool{
		Name:        "delete_site",
		Description: "Permanently delete a site and all its files. This cannot be undone. An admin of a shared site cannot delete it.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in siteArgs) (*sdk.CallToolResult, *deleteResult, error) {
		if err := ops.DeleteSite(ctx, auth, in.ref()); err != nil {
			return nil, nil, err
		}
		return nil, &deleteResult{Status: "deleted", EditID: in.EditID}, nil
	})

	addTool(s, auth, &sdk.Tool{
		Name: "add_domain",
		Description: "Attach a custom domain to a site. Enterprise instances only. " +
			"The domain is attached once its DNS proves it belongs to this site: until then the result lists it under " +
			"pending_domains with the TXT record (or CNAME) to create, and its warnings say what the check found. " +
			"Create the record, then call add_domain again, or wait: the instance re-checks pending domains itself. " +
			"On a container site the domain serves one of the HTTP ports the compose file lists under http: — target, " +
			"as service:port, or by default the port of the site's own address. " +
			"The domain may carry a path (example.com/docs): the site is then served under that path, " +
			"and other sites of the same account can serve the rest of the host. A site under a path must be built for it " +
			"(e.g. Astro's base option); the result's warnings say when its index.html links outside the path. " +
			"A host another site of the same account already holds needs no new DNS record.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in addDomainArgs) (*sdk.CallToolResult, *SiteResult, error) {
		return out(ops.AddDomain(ctx, auth, in.ref(), in.Domain, in.Target))
	})

	addTool(s, auth, &sdk.Tool{
		Name:        "remove_domain",
		Description: "Detach a custom domain from a site.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in domainArgs) (*sdk.CallToolResult, *SiteResult, error) {
		return out(ops.RemoveDomain(ctx, auth, in.ref(), in.Domain))
	})

	addTool(s, auth, &sdk.Tool{
		Name: "set_domain_redirect",
		Description: "Make one of a site's verified custom domains redirect to another of its verified custom domains — " +
			"example.net to example.com, www.example.com to example.com — keeping the path and query. The instance " +
			"answers the redirect itself, on the domain's own certificate. code is 301 (the default), 302, 307 or 308. " +
			"An empty to makes the domain serve the site again. A redirect is one hop: its target must serve the site " +
			"itself. Enterprise instances only.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in redirectArgs) (*sdk.CallToolResult, *SiteResult, error) {
		return out(ops.SetDomainRedirect(ctx, auth, in.ref(), in.Domain, in.To, in.Code))
	})

	addTool(s, auth, &sdk.Tool{
		Name: "set_domain_target",
		Description: "Point a container site's custom domain at another of its HTTP ports — target is service:port, one " +
			"the compose file (sitebin-container-compose.yaml) lists under http:. The project does not restart. " +
			"Enterprise instances only.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in domainTargetArgs) (*sdk.CallToolResult, *SiteResult, error) {
		return out(ops.SetDomainTarget(ctx, auth, in.ref(), in.Domain, in.Target))
	})

	addTool(s, auth, &sdk.Tool{
		Name: "set_view_address",
		Description: "Set what a site's generated address (its view_url) does once the site has a custom domain: serve " +
			"(the default), off (visitors get \"not found\"), or redirect to one of its verified custom domains with " +
			"code 301 (the default), 302, 307 or 308, keeping the path and query. off and redirect need a custom domain " +
			"that serves the site; should that domain ever be detached, the generated address serves again on its own. " +
			"A container site has one generated address per HTTP port (see addresses): endpoint (service:port) names " +
			"which, and off needs a custom domain serving that same port.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in viewAddressArgs) (*sdk.CallToolResult, *SiteResult, error) {
		return out(ops.SetViewAddress(ctx, auth, in.ref(), in.Endpoint, in.Mode, in.To, in.Code))
	})

	addTool(s, auth, &sdk.Tool{
		Name:        "download_site",
		Description: "Download a site's files as a zip archive, returned as an attached resource.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in siteArgs) (*sdk.CallToolResult, any, error) {
		zip, err := ops.DownloadSite(ctx, auth, in.ref())
		if err != nil {
			return nil, nil, err
		}
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.EmbeddedResource{
			Resource: &sdk.ResourceContents{
				URI:      "sitebin://" + in.EditID + ".zip",
				MIMEType: "application/zip",
				Blob:     zip,
			},
		}}}, nil, nil
	})

	addTool(s, auth, &sdk.Tool{
		Name: "open_upload",
		Description: "Get a short-lived token and URLs to upload files with your own HTTP client, for files " +
			"too large to pass to write_files (anything beyond a few hundred KB). Only useful if you can run " +
			"curl or make HTTP requests; otherwise use write_files. The token expires 5 minutes after its " +
			"last use, and after an hour at the latest; call open_upload again for a new one.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in siteArgs) (*sdk.CallToolResult, *UploadResult, error) {
		r, err := ops.OpenUpload(ctx, auth, in.ref())
		if err != nil {
			return nil, nil, err
		}
		return nil, r, nil
	})

	addTool(s, auth, &sdk.Tool{
		Name: "list_forms",
		Description: "List a site's email forms with their status and the HTML snippet for each. A form mails what visitors " +
			"submit to one recipient, who confirmed by email. Each submission arrives as a plain-text email (no HTML) from " +
			"the form's name: the fields in form order, then the visitor's files and a submission.json with the same data " +
			"attached.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in siteArgs) (*sdk.CallToolResult, *FormsResult, error) {
		return formsOut(ops.ListForms(ctx, auth, in.ref()))
	})

	addTool(s, auth, &sdk.Tool{
		Name: "add_form",
		Description: "Add an email form to a site. The recipient gets one email to confirm; until they click it the form is " +
			"pending and refuses every submission, so do not tell the user it works before then. When the connected " +
			"account owns the site and already holds the address (its verified sign-in address, or one that confirmed " +
			"another of its forms), the form is active at once and no email is sent: read the returned status. Paste the returned " +
			"snippet into a page of the site with write_files. Needs an instance with form mail configured; plans limit " +
			"the forms per site. Each submission arrives as a plain-text email, not a designed one: the fields in form " +
			"order, the visitor's files and a submission.json attached. With webhook_url the same JSON is also posted to a " +
			"URL of the user's, once that is verified (manage_form_webhook). Tell the user to add the sender address to their " +
			"contacts or safe senders once confirmed, so a mail filter never holds a message back.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in formArgs) (*sdk.CallToolResult, *FormsResult, error) {
		return formsOut(ops.AddForm(ctx, auth, in.ref(), in.Form))
	})

	addTool(s, auth, &sdk.Tool{
		Name: "update_form",
		Description: "Change a form's name, recipient, captcha, attachments, thank-you page or webhook. A new recipient has to " +
			"confirm by email again before the form works, unless the connected account owns the site and already holds " +
			"the address (as for add_form): then the form stays active.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in formUpdateArgs) (*sdk.CallToolResult, *FormsResult, error) {
		return formsOut(ops.UpdateForm(ctx, auth, in.ref(), in.Key, in.Form))
	})

	addTool(s, auth, &sdk.Tool{
		Name:        "remove_form",
		Description: "Delete a form. Pages that still post to it get an error.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in formKeyArgs) (*sdk.CallToolResult, *FormsResult, error) {
		return formsOut(ops.RemoveForm(ctx, auth, in.ref(), in.Key))
	})

	addTool(s, auth, &sdk.Tool{
		Name: "resend_form_confirmation",
		Description: "Email a form's recipient the confirmation link again, for a form that is pending or that its recipient stopped. " +
			"A pending form whose recipient the connected owner account already holds becomes active instead, with no email; " +
			"a stopped form always asks its recipient.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in formKeyArgs) (*sdk.CallToolResult, *FormsResult, error) {
		return formsOut(ops.ResendFormConfirmation(ctx, auth, in.ref(), in.Key))
	})

	addTool(s, auth, &sdk.Tool{
		Name: "manage_form_webhook",
		Description: "Work with a form's webhook, which add_form or update_form set with webhook_url. A new webhook receives " +
			"one request with a verification code; ask the user for the code they find at the receiving end and pass it with " +
			"action verify, only then are submissions posted. send_code sends the code again and restarts a stopped webhook, " +
			"new_secret replaces the signing secret (the old one stays valid for 24 hours) and shows the new one once, test " +
			"posts a sample submission and answers what the endpoint said. Requests are signed as Standard Webhooks " +
			"describes (webhook-id, webhook-timestamp, webhook-signature). The email is always sent too: a submission the " +
			"webhook misses after three attempts is in the recipient's mailbox.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in formWebhookArgs) (*sdk.CallToolResult, *FormsResult, error) {
		return formsOut(ops.ManageFormWebhook(ctx, auth, in.ref(), in.Key, in.Action, in.Code))
	})

	return s
}

// ---- tool argument and result types ----
//
// The site-addressing fields are repeated rather than embedded because the
// SDK infers each tool's JSON schema from its argument struct, and an embedded
// struct would nest them under a field name the agent then has to get right.

type noArgs struct{}

type siteArgs struct {
	EditID       string `json:"edit_id" jsonschema:"the site's edit id, as returned by create_site or list_sites"`
	EditPassword string `json:"edit_password,omitempty" jsonschema:"the site's edit password; not needed when the connection uses an account API token that owns this site"`
}

func (a siteArgs) ref() SiteRef { return SiteRef{EditID: a.EditID, EditPassword: a.EditPassword} }

type pathArgs struct {
	EditID       string `json:"edit_id" jsonschema:"the site's edit id"`
	EditPassword string `json:"edit_password,omitempty" jsonschema:"the site's edit password; not needed with an owning account API token"`
	Path         string `json:"path" jsonschema:"the file's path inside the site, e.g. index.html or assets/app.js"`
}

func (a pathArgs) ref() SiteRef { return SiteRef{EditID: a.EditID, EditPassword: a.EditPassword} }

type domainArgs struct {
	EditID       string `json:"edit_id" jsonschema:"the site's edit id"`
	EditPassword string `json:"edit_password,omitempty" jsonschema:"the site's edit password; not needed with an owning account API token"`
	Domain       string `json:"domain" jsonschema:"the custom domain, optionally with a path, e.g. docs.example.com or example.com/docs"`
}

func (a domainArgs) ref() SiteRef { return SiteRef{EditID: a.EditID, EditPassword: a.EditPassword} }

type addDomainArgs struct {
	EditID       string `json:"edit_id" jsonschema:"the site's edit id"`
	EditPassword string `json:"edit_password,omitempty" jsonschema:"the site's edit password; not needed with an owning account API token"`
	Domain       string `json:"domain" jsonschema:"the custom domain, optionally with a path, e.g. docs.example.com or example.com/docs"`
	Target       string `json:"target,omitempty" jsonschema:"container sites only: the HTTP port the domain serves, as service:port (e.g. app:3000), one the compose file lists under http:; default: the port of the site's own address"`
}

func (a addDomainArgs) ref() SiteRef { return SiteRef{EditID: a.EditID, EditPassword: a.EditPassword} }

type domainTargetArgs struct {
	EditID       string `json:"edit_id" jsonschema:"the site's edit id"`
	EditPassword string `json:"edit_password,omitempty" jsonschema:"the site's edit password; not needed with an owning account API token"`
	Domain       string `json:"domain" jsonschema:"a custom domain of this container site, optionally with a path"`
	Target       string `json:"target" jsonschema:"the HTTP port it serves, as service:port, one the compose file lists under http:"`
}

func (a domainTargetArgs) ref() SiteRef {
	return SiteRef{EditID: a.EditID, EditPassword: a.EditPassword}
}

type redirectArgs struct {
	EditID       string `json:"edit_id" jsonschema:"the site's edit id"`
	EditPassword string `json:"edit_password,omitempty" jsonschema:"the site's edit password; not needed with an owning account API token"`
	Domain       string `json:"domain" jsonschema:"the custom domain that redirects, optionally with a path, e.g. www.example.com or example.com/old"`
	To           string `json:"to,omitempty" jsonschema:"another verified custom domain of this site, optionally with a path, e.g. example.com; empty makes the domain serve the site again"`
	Code         int    `json:"code,omitempty" jsonschema:"301 (the default), 302, 307 or 308"`
}

func (a redirectArgs) ref() SiteRef { return SiteRef{EditID: a.EditID, EditPassword: a.EditPassword} }

type viewAddressArgs struct {
	EditID       string `json:"edit_id" jsonschema:"the site's edit id"`
	EditPassword string `json:"edit_password,omitempty" jsonschema:"the site's edit password; not needed with an owning account API token"`
	Mode         string `json:"mode" jsonschema:"serve, off or redirect"`
	To           string `json:"to,omitempty" jsonschema:"with redirect: a verified custom domain of this site"`
	Code         int    `json:"code,omitempty" jsonschema:"with redirect: 301 (the default), 302, 307 or 308"`
	Endpoint     string `json:"endpoint,omitempty" jsonschema:"container sites only: which HTTP port's generated address, as service:port; default: the one at view_url"`
}

func (a viewAddressArgs) ref() SiteRef {
	return SiteRef{EditID: a.EditID, EditPassword: a.EditPassword}
}

type createArgs struct {
	Files    []File   `json:"files,omitempty" jsonschema:"the files to publish; may be empty, and filled later with write_files"`
	Settings Settings `json:"settings,omitempty" jsonschema:"optional settings for the new site"`
	Domains  []string `json:"custom_domains,omitempty" jsonschema:"custom domains to attach; enterprise instances only"`
}

type updateArgs struct {
	EditID       string   `json:"edit_id" jsonschema:"the site's edit id"`
	EditPassword string   `json:"edit_password,omitempty" jsonschema:"the site's edit password; not needed with an owning account API token"`
	Settings     Settings `json:"settings" jsonschema:"the settings to change; omitted fields are left alone"`
}

func (a updateArgs) ref() SiteRef { return SiteRef{EditID: a.EditID, EditPassword: a.EditPassword} }

type writeArgs struct {
	EditID       string `json:"edit_id" jsonschema:"the site's edit id"`
	EditPassword string `json:"edit_password,omitempty" jsonschema:"the site's edit password; not needed with an owning account API token"`
	Files        []File `json:"files" jsonschema:"the files to write"`
	Replace      bool   `json:"replace,omitempty" jsonschema:"make the site contain exactly these files; the old ones are removed only once every new one is written"`
}

func (a writeArgs) ref() SiteRef { return SiteRef{EditID: a.EditID, EditPassword: a.EditPassword} }

type formArgs struct {
	EditID       string    `json:"edit_id" jsonschema:"the site's edit id"`
	EditPassword string    `json:"edit_password,omitempty" jsonschema:"the site's edit password; not needed with an owning account API token"`
	Form         FormInput `json:"form" jsonschema:"the form's settings; name and recipient are required"`
}

func (a formArgs) ref() SiteRef { return SiteRef{EditID: a.EditID, EditPassword: a.EditPassword} }

type formKeyArgs struct {
	EditID       string `json:"edit_id" jsonschema:"the site's edit id"`
	EditPassword string `json:"edit_password,omitempty" jsonschema:"the site's edit password; not needed with an owning account API token"`
	Key          string `json:"key" jsonschema:"the form's key, as list_forms returns it"`
}

func (a formKeyArgs) ref() SiteRef { return SiteRef{EditID: a.EditID, EditPassword: a.EditPassword} }

type formUpdateArgs struct {
	EditID       string    `json:"edit_id" jsonschema:"the site's edit id"`
	EditPassword string    `json:"edit_password,omitempty" jsonschema:"the site's edit password; not needed with an owning account API token"`
	Key          string    `json:"key" jsonschema:"the form's key, as list_forms returns it"`
	Form         FormInput `json:"form" jsonschema:"the settings to change; omitted fields are left alone"`
}

func (a formUpdateArgs) ref() SiteRef { return SiteRef{EditID: a.EditID, EditPassword: a.EditPassword} }

type formWebhookArgs struct {
	EditID       string `json:"edit_id" jsonschema:"the site's edit id"`
	EditPassword string `json:"edit_password,omitempty" jsonschema:"the site's edit password; not needed with an owning account API token"`
	Key          string `json:"key" jsonschema:"the form's key, as list_forms returns it"`
	Action       string `json:"action" jsonschema:"send_code, verify, new_secret or test"`
	Code         string `json:"code,omitempty" jsonschema:"for verify: the code the webhook received"`
}

func (a formWebhookArgs) ref() SiteRef {
	return SiteRef{EditID: a.EditID, EditPassword: a.EditPassword}
}

type listResult struct {
	Sites []SiteSummary `json:"sites"`
}

type filesResult struct {
	Files []FileInfo `json:"files"`
}

type deleteResult struct {
	Status string `json:"status"`
	EditID string `json:"edit_id"`
}

// out adapts an (*SiteResult, error) pair to the SDK's three-value handler
// signature, so the tool bodies do not each repeat the same shuffle.
func out(r *SiteResult, err error) (*sdk.CallToolResult, *SiteResult, error) {
	if err != nil {
		return nil, nil, err
	}
	return nil, r, nil
}

func formsOut(r *FormsResult, err error) (*sdk.CallToolResult, *FormsResult, error) {
	if err != nil {
		return nil, nil, err
	}
	return nil, r, nil
}

func ptr[T any](v T) *T { return &v }

// openOutputSchema is the output schema the SDK would infer for Out, with no
// object in it closed to new fields. A client that cached a tool's schema
// validates every result against it (go-sdk's client does), so with the
// inferred additionalProperties: false a result gaining a field — cache_rules,
// 2026-11-11 — failed in every client that had not reconnected, although the
// call had done its work. Results may grow; input schemas stay closed, so an
// unknown argument is still refused. nil for a tool without structured output.
func openOutputSchema[Out any](tool string) *jsonschema.Schema {
	rt := reflect.TypeFor[Out]()
	if rt == reflect.TypeFor[any]() {
		return nil
	}
	if rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	schema, err := jsonschema.ForType(rt, &jsonschema.ForOptions{})
	if err != nil {
		panic("mcp: tool " + tool + ": output schema: " + err.Error())
	}
	openObjects(schema)
	return schema
}

// openObjects drops every "additionalProperties": false in s, at any depth. A
// map's value schema (additionalProperties as a schema) stays.
func openObjects(s *jsonschema.Schema) {
	if s == nil {
		return
	}
	if s.AdditionalProperties != nil {
		if raw, err := json.Marshal(s.AdditionalProperties); err == nil && string(raw) == "false" {
			s.AdditionalProperties = nil
		} else {
			openObjects(s.AdditionalProperties)
		}
	}
	for _, p := range s.Properties {
		openObjects(p)
	}
	for _, p := range s.PatternProperties {
		openObjects(p)
	}
	for _, d := range s.Defs {
		openObjects(d)
	}
	for _, d := range s.Definitions {
		openObjects(d)
	}
	openObjects(s.Items)
	for _, list := range [][]*jsonschema.Schema{s.PrefixItems, s.AnyOf, s.AllOf, s.OneOf} {
		for _, x := range list {
			openObjects(x)
		}
	}
}
