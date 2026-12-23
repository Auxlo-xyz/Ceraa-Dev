package onboarding

// Workflow templates for problem-first setup. Each template is a fixed,
// reviewed plan: a business details file seed with placeholder fields, scheduled
// jobs that only draft and report to the owner, and one skill file that
// states the rules. Nothing in a template sends anything externally.
// Jobs check the business details file first and stop with a missing-data report
// while placeholders are unfilled, so applying a template before any
// data source is connected is safe and does no external work.

type JobSpec struct {
	Key    string `json:"key"`
	Name   string `json:"name"`
	Cron   string `json:"cron"`
	Prompt string `json:"prompt"`
}

type PackField struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Placeholder string `json:"placeholder"`
}

type Template struct {
	ID            string      `json:"id"`
	Name          string      `json:"name"`
	Problem       string      `json:"problem"`
	BusinessTypes []string    `json:"business_types"`
	Summary       string      `json:"summary"`
	PackFields    []PackField `json:"pack_fields"`
	DataSources   []string    `json:"data_sources"`
	ApprovalGates []string    `json:"approval_gates"`
	Jobs          []JobSpec   `json:"jobs"`
	SkillName     string      `json:"skill_name"`
	SkillBody     string      `json:"-"`
}

// draftOnly is appended to every job prompt. It is the safety contract:
// local reads, drafts for the owner, no external sends, placeholders
// stop the run instead of being guessed around.
const draftOnly = " First read the business details file. If any needed detail is still blank, say exactly which ones are missing and stop. Do not guess. Drafts are for the user only. Do not send email, messages or posts to anyone, and do not change anything outside this machine. Where a number matters, say where it came from. Anything that would leave this machine needs the user to say yes first."

func jobPrompt(task string) string { return task + draftOnly }

var templates = []Template{
	{
		ID:            "agency-reporting",
		Name:          "Agency client reporting",
		Problem:       "Client reports take hours to assemble every week",
		BusinessTypes: []string{"agency", "consultancy", "freelancer"},
		Summary:       "A weekly draft report per client list, built from connected sources, checked by you before anything is sent.",
		PackFields: []PackField{
			{Key: "business_name", Label: "Business name", Placeholder: "TODO: your agency name"},
			{Key: "clients", Label: "Clients", Placeholder: "TODO: client names, one per line"},
			{Key: "report_sections", Label: "Report sections", Placeholder: "TODO: sections each report must contain"},
			{Key: "tone", Label: "Tone", Placeholder: "TODO: plain, formal, or your own wording rules"},
		},
		DataSources:   []string{"Analytics or ad account exports", "Project tracker or task list", "Shared drive or folder with client files"},
		ApprovalGates: []string{"You approve each report before it is sent to a client", "You connect each data source; setup connects nothing"},
		Jobs: []JobSpec{
			{Key: "weekly-draft", Name: "Agency report draft", Cron: "0 8 * * 1", Prompt: jobPrompt("Prepare this week's client report drafts from the business details file at the path named in the agency-reporting skill. One draft per client. List missing data per client instead of filling gaps.")},
			{Key: "data-check", Name: "Agency data check", Cron: "0 16 * * 5", Prompt: jobPrompt("Check whether the data needed for Monday's client reports is present and current. Report gaps only. Do not draft reports in this run.")},
		},
		SkillName: "agency-reporting",
		SkillBody: "# Agency client reporting\n\nUse when drafting client reports or checking report data.\n\n1. Read the business details file named in the job prompt. It lists clients, sections, and tone.\n2. Use only connected sources. Name the source beside every number.\n3. Draft for you. Never send a report to a client.\n4. If data for a client is missing or stale, say so in the draft. Do not estimate.\n",
	},
	{
		ID:            "lead-follow-up",
		Name:          "Lead follow-up",
		Problem:       "Leads go cold because follow-up is manual",
		BusinessTypes: []string{"agency", "smb", "sales", "freelancer"},
		Summary:       "A daily list of leads due for follow-up with draft messages. You review and send. Nothing is sent for you.",
		PackFields: []PackField{
			{Key: "business_name", Label: "Business name", Placeholder: "TODO: your business name"},
			{Key: "offer", Label: "Offer", Placeholder: "TODO: what you sell, in one or two lines"},
			{Key: "lead_source", Label: "Lead source", Placeholder: "TODO: where leads are recorded (sheet, CRM, inbox)"},
			{Key: "follow_up_cadence", Label: "Follow-up cadence", Placeholder: "TODO: days between touches, and when to stop"},
		},
		DataSources:   []string{"Lead list (sheet or CRM export)", "Inbox or form submissions, if you connect them"},
		ApprovalGates: []string{"You review and send every follow-up message", "You connect the lead source; setup connects nothing"},
		Jobs: []JobSpec{
			{Key: "daily-due", Name: "Leads due for follow-up", Cron: "0 9 * * 1-5", Prompt: jobPrompt("From the lead source named in the business details file, list leads due for follow-up today under the cadence in those details. Draft one short message per lead for you to review.")},
			{Key: "weekly-stale", Name: "Stale leads review", Cron: "0 9 * * 1", Prompt: jobPrompt("List leads with no activity past the stop rule in the business details file. Recommend close or one final touch per lead. Do not contact anyone.")},
		},
		SkillName: "lead-follow-up",
		SkillBody: "# Lead follow-up\n\nUse when listing due leads or drafting follow-up messages.\n\n1. Read the business details file named in the job prompt for the offer, lead source, and cadence.\n2. Draft messages for the owner only. Never send to a lead.\n3. Keep drafts short and specific to the lead's last interaction. No invented history.\n4. If the lead source is not connected, report that and stop.\n",
	},
	{
		ID:            "support-triage",
		Name:          "Support triage",
		Problem:       "Support messages pile up and urgent ones get missed",
		BusinessTypes: []string{"smb", "saas", "agency", "ecommerce"},
		Summary:       "A morning triage summary: urgent items first, grouped by type, with draft replies for your approval.",
		PackFields: []PackField{
			{Key: "business_name", Label: "Business name", Placeholder: "TODO: your business name"},
			{Key: "products", Label: "Products or services", Placeholder: "TODO: what customers ask about"},
			{Key: "urgent_rules", Label: "Urgent rules", Placeholder: "TODO: what counts as urgent (payments, outages, deadlines)"},
			{Key: "reply_tone", Label: "Reply tone", Placeholder: "TODO: how replies should read"},
		},
		DataSources:   []string{"Support inbox or helpdesk export", "FAQ or help documents, if you provide them"},
		ApprovalGates: []string{"You approve every reply before it is sent", "You connect the inbox; setup connects nothing"},
		Jobs: []JobSpec{
			{Key: "morning-triage", Name: "Support triage summary", Cron: "0 8 * * 1-5", Prompt: jobPrompt("Summarize open support items from the source named in the business details file. Urgent items first under the urgent rules in those details, then grouped by type. Draft replies for the urgent items only.")},
			{Key: "weekly-patterns", Name: "Support patterns review", Cron: "0 10 * * 5", Prompt: jobPrompt("Review this week's support items and list recurring questions with counts. Suggest FAQ entries as drafts. Do not publish anything.")},
		},
		SkillName: "support-triage",
		SkillBody: "# Support triage\n\nUse when summarizing support items or drafting replies.\n\n1. Read the business details file named in the job prompt for products, urgent rules, and tone.\n2. Urgent first, then grouped. Quote the customer's words for urgent items.\n3. Draft replies for you. Never send a reply.\n4. If the support source is not connected, report that and stop.\n",
	},
	{
		ID:            "dev-ops",
		Name:          "Dev and ops watch",
		Problem:       "Repos, deploys, and failures need a daily check",
		BusinessTypes: []string{"dev-team", "startup", "freelancer"},
		Summary:       "A weekday digest of repo and service state from local checks, plus a weekly summary. I only look, I do not change anything.",
		PackFields: []PackField{
			{Key: "repos", Label: "Repositories", Placeholder: "TODO: repo paths or names to watch"},
			{Key: "services", Label: "Services", Placeholder: "TODO: services and where their status is checked"},
			{Key: "deploy_rules", Label: "Deploy rules", Placeholder: "TODO: what must be true before a deploy, and who approves"},
		},
		DataSources:   []string{"Local git repositories", "Service status checks or status checks you name"},
		ApprovalGates: []string{"Deploys, restarts, and config changes need you to say yes first", "Jobs run read-only checks unless the user asks otherwise"},
		Jobs: []JobSpec{
			{Key: "daily-digest", Name: "Dev ops digest", Cron: "0 8 * * 1-5", Prompt: jobPrompt("Check the repositories and services named in the business details file with look-only commands. Report branch state, failing checks, and service status. Do not commit, push, deploy, or restart anything.")},
			{Key: "weekly-summary", Name: "Dev ops weekly summary", Cron: "0 17 * * 5", Prompt: jobPrompt("Summarize this week's changes across the repositories in the business details file from git history. List open risks and unfinished work. Look only, change nothing.")},
		},
		SkillName: "dev-ops-watch",
		SkillBody: "# Dev and ops watch\n\nUse for repo and service status checks.\n\n1. Read the business details file named in the job prompt for repos, services, and deploy rules.\n2. Look-only commands in scheduled runs: status, log, diff, health checks.\n3. Never deploy, restart, push, or change config without the user to say yes in the current conversation.\n4. Report failures with the exact command output that shows them.\n",
	},
	{
		ID:            "security-conscious",
		Name:          "Security-conscious operations",
		Problem:       "Client data cannot go to cloud tools, but the work still needs doing",
		BusinessTypes: []string{"law", "finance", "health-adjacent", "consultancy"},
		Summary:       "Local-only document and deadline tracking with an a record of what happened. Data stays on this machine; sends need your approval.",
		PackFields: []PackField{
			{Key: "business_name", Label: "Business name", Placeholder: "TODO: your firm or practice name"},
			{Key: "document_roots", Label: "Document folders", Placeholder: "TODO: local folders Ceraa may read"},
			{Key: "deadline_source", Label: "Deadline source", Placeholder: "TODO: where deadlines are recorded"},
			{Key: "handling_rules", Label: "Handling rules", Placeholder: "TODO: what must never leave this machine"},
		},
		DataSources:   []string{"Local document folders you name", "Local deadline list or calendar export"},
		ApprovalGates: []string{"Nothing leaves this machine without you saying yes first", "Only the folders named in the business details file are read"},
		Jobs: []JobSpec{
			{Key: "deadline-check", Name: "Deadline check", Cron: "0 8 * * 1-5", Prompt: jobPrompt("Check the deadline source named in the business details file and list items due in the next seven days, soonest first. Read only the folders named in those details. Do not copy documents anywhere.")},
			{Key: "weekly-review", Name: "Weekly operations review", Cron: "0 16 * * 5", Prompt: jobPrompt("Summarize the week from local sources named in the business details file: deadlines met, deadlines at risk, documents changed. Keep client detail to the minimum needed.")},
		},
		SkillName: "security-conscious-ops",
		SkillBody: "# Security-conscious operations\n\nUse for local document and deadline work.\n\n1. Read the business details file named in the job prompt. Read only the folders it names.\n2. Client data stays on this machine. No external sends, uploads, or cloud tools.\n3. Summaries use the minimum client detail needed for the task.\n4. Anything that would leave this machine needs the user to say yes first.\n",
	},
}

// Templates returns the catalogue in display order.
func Templates() []Template {
	out := make([]Template, len(templates))
	copy(out, templates)
	return out
}

// TemplateByID resolves one template.
func TemplateByID(id string) (Template, bool) {
	for _, t := range templates {
		if t.ID == id {
			return t, true
		}
	}
	return Template{}, false
}

// BusinessTypes is the fixed list the setup flow offers. Free text is
// also accepted and stored as given.
func BusinessTypes() []string {
	return []string{"agency", "smb", "saas", "ecommerce", "dev-team", "startup", "freelancer", "law", "finance", "health-adjacent", "consultancy", "other"}
}
