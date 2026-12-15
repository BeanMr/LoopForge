package engine

import (
	"agentflow/internal/apperr"
	"agentflow/internal/domain"
	"agentflow/internal/locale"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const DefaultRepositoryScopeArtifactName = "repository-scope"

var dynamicBranchPattern = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
var dynamicSlugSanitizer = regexp.MustCompile(`[^a-z0-9-]+`)

type trustedRepoOrigin struct {
	Scheme    string // https, http, ssh
	Host      string // lowercased host[:port]
	Namespace string // e.g. "visionflow/vf-rd"
	Project   string // e.g. "visionflow/vf-rd/hipilot-architecture"
	RepoSlug  string // e.g. "hipilot-architecture"
}

// RunRepositoryScopeSnapshot is returned to the UI/API so approval cards and
// delivery views can inspect provisional, proposed, frozen, and expanded repos.
type RunRepositoryScopeSnapshot struct {
	Dynamic        bool                         `json:"dynamic"`
	BindingState   string                       `json:"bindingState,omitempty"`
	WorkBranch     string                       `json:"workBranch,omitempty"`
	TrustedHost    string                       `json:"trustedHost,omitempty"`
	TrustedOrg     string                       `json:"trustedOrg,omitempty"`
	ArtifactName   string                       `json:"artifactName,omitempty"`
	Repositories   []domain.RepositoryContext   `json:"repositories"`
	Proposed       []domain.RepositoryScopeEntry `json:"proposed,omitempty"`
	Expanded       []domain.RepositoryContext   `json:"expanded,omitempty"`
}

func validDynamicBranchName(branch string) bool {
	branch = strings.TrimSpace(branch)
	if branch == "" || !dynamicBranchPattern.MatchString(branch) {
		return false
	}
	if strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") {
		return false
	}
	if strings.Contains(branch, "..") || strings.Contains(branch, "//") {
		return false
	}
	return true
}

func parseTrustedRepoOrigin(rawURL string) (trustedRepoOrigin, error) {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return trustedRepoOrigin{}, fmt.Errorf("repository clone URL is empty")
	}
	var scheme, host, repoPath string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return trustedRepoOrigin{}, fmt.Errorf("invalid repository URL: %w", err)
		}
		scheme = strings.ToLower(strings.TrimSpace(u.Scheme))
		if scheme != "https" && scheme != "http" && scheme != "ssh" {
			return trustedRepoOrigin{}, fmt.Errorf("unsupported repository URL scheme %q", scheme)
		}
		if (scheme == "https" || scheme == "http") && u.User != nil {
			return trustedRepoOrigin{}, fmt.Errorf("repository URL must not embed credentials")
		}
		if u.RawQuery != "" || u.Fragment != "" {
			return trustedRepoOrigin{}, fmt.Errorf("repository URL must not contain query or fragment")
		}
		host = strings.ToLower(strings.TrimSpace(u.Host))
		repoPath = strings.Trim(u.Path, "/")
	} else if colon := strings.IndexByte(raw, ':'); colon > 0 && strings.Contains(raw[:colon], "@") {
		// SCP-like SSH remote: git@host:group/repo.git
		at := strings.IndexByte(raw[:colon], '@')
		scheme = "ssh"
		host = strings.ToLower(strings.TrimSpace(raw[at+1 : colon]))
		repoPath = strings.Trim(raw[colon+1:], "/")
	} else {
		return trustedRepoOrigin{}, fmt.Errorf("unsupported repository URL format %q", domain.StripURLCredentials(raw))
	}
	if host == "" {
		return trustedRepoOrigin{}, fmt.Errorf("repository URL missing host")
	}
	repoPath = strings.TrimSuffix(repoPath, ".git")
	repoPath = strings.Trim(repoPath, "/")
	parts := strings.Split(repoPath, "/")
	if len(parts) < 2 {
		return trustedRepoOrigin{}, fmt.Errorf("repository path %q must include group and repo name", repoPath)
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, " \t\r\n\\") {
			return trustedRepoOrigin{}, fmt.Errorf("invalid repository path segment %q", seg)
		}
	}
	slug := parts[len(parts)-1]
	namespace := strings.Join(parts[:len(parts)-1], "/")
	return trustedRepoOrigin{
		Scheme:    scheme,
		Host:      host,
		Namespace: strings.ToLower(namespace),
		Project:   strings.Join(parts, "/"),
		RepoSlug:  slug,
	}, nil
}

func isSameTrustedRepoOrigin(entry, candidate trustedRepoOrigin) bool {
	if entry.Host == "" || candidate.Host == "" || entry.Host != candidate.Host {
		return false
	}
	if entry.Namespace == "" || candidate.Namespace == "" {
		return false
	}
	return candidate.Namespace == entry.Namespace || strings.HasPrefix(candidate.Namespace, entry.Namespace+"/")
}

func normalizeRepoKey(cloneURL string) string {
	origin, err := parseTrustedRepoOrigin(cloneURL)
	if err != nil {
		return strings.ToLower(strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(domain.StripURLCredentials(cloneURL)), "/"), ".git"))
	}
	return origin.Host + "/" + strings.ToLower(origin.Project)
}

func buildRepoURLFromOrigin(entry domain.RepositoryContext, origin trustedRepoOrigin, projectPath string) (cloneURL, webURL string) {
	cleanPath := strings.TrimSuffix(strings.Trim(strings.TrimSpace(projectPath), "/"), ".git")
	if entry.Provider == domain.RepositoryProviderSSH || origin.Scheme == "ssh" {
		cloneURL = fmt.Sprintf("git@%s:%s.git", origin.Host, cleanPath)
		webURL = fmt.Sprintf("https://%s/%s", origin.Host, cleanPath)
		return cloneURL, webURL
	}
	scheme := origin.Scheme
	if scheme == "" {
		scheme = "https"
	}
	cloneURL = fmt.Sprintf("%s://%s/%s.git", scheme, origin.Host, cleanPath)
	webURL = fmt.Sprintf("%s://%s/%s", scheme, origin.Host, cleanPath)
	return cloneURL, webURL
}

func dynamicRepoID(slug, branch string) string {
	s := dynamicSlugSanitizer.ReplaceAllString(strings.ToLower(strings.TrimSpace(slug)), "-")
	b := dynamicSlugSanitizer.ReplaceAllString(strings.ToLower(strings.TrimSpace(branch)), "-")
	s = strings.Trim(s, "-")
	b = strings.Trim(b, "-")
	if s == "" {
		s = "repo"
	}
	if b == "" {
		b = "main"
	}
	return "auto-" + s + "-" + b
}

func assignDynamicWorkspaceDirs(existing []domain.RepositoryContext, merged []domain.RepositoryContext) {
	used := map[string]bool{}
	for _, rc := range existing {
		if dir := strings.TrimSpace(rc.WorkspaceDir); dir != "" {
			used[dir] = true
		}
	}
	for i := range merged {
		if dir := strings.TrimSpace(merged[i].WorkspaceDir); dir != "" {
			used[dir] = true
			continue
		}
		base := dynamicSlugSanitizer.ReplaceAllString(strings.ToLower(strings.TrimSpace(merged[i].Name)), "-")
		if origin, err := parseTrustedRepoOrigin(merged[i].CloneURL); err == nil && origin.RepoSlug != "" {
			base = dynamicSlugSanitizer.ReplaceAllString(strings.ToLower(origin.RepoSlug), "-")
		}
		base = strings.Trim(base, "-")
		if base == "" {
			base = fmt.Sprintf("repo-%d", i+1)
		}
		branchSlug := strings.Trim(dynamicSlugSanitizer.ReplaceAllString(strings.ToLower(strings.TrimSpace(merged[i].BaseBranch)), "-"), "-")
		candidate := base
		if branchSlug != "" {
			candidate = base + "--" + branchSlug
		}
		if used[candidate] {
			for n := 2; ; n++ {
				alt := fmt.Sprintf("%s-%d", candidate, n)
				if !used[alt] {
					candidate = alt
					break
				}
			}
		}
		merged[i].WorkspaceDir = candidate
		used[candidate] = true
	}
}

func (e *Engine) entryRepositoryForRun(r domain.Run) (domain.RepositoryContext, trustedRepoOrigin, error) {
	repos := r.RepositoryContexts()
	if len(repos) == 0 {
		return domain.RepositoryContext{}, trustedRepoOrigin{}, fmt.Errorf("run has no entry repository to establish trusted Git origin")
	}
	entry := repos[0]
	for _, rc := range repos {
		if rc.BindingSource == domain.RepositoryBindingSourceInitial {
			entry = rc
			break
		}
	}
	origin, err := parseTrustedRepoOrigin(entry.CloneURL)
	if err != nil {
		return entry, trustedRepoOrigin{}, fmt.Errorf("invalid entry repository URL: %w", err)
	}
	return entry, origin, nil
}

func (e *Engine) resolveDynamicRepository(r domain.Run, entry domain.RepositoryContext, trusted trustedRepoOrigin, spec domain.RepositoryScopeEntry) (domain.RepositoryContext, error) {
	projectID := strings.TrimSpace(r.ExecutionContext.ProjectID)
	branch := strings.TrimSpace(spec.BaseBranch)
	if branch == "" {
		branch = strings.TrimSpace(entry.BaseBranch)
	}
	if branch == "" {
		branch = strings.TrimSpace(entry.DefaultBranch)
	}
	if !validDynamicBranchName(branch) {
		return domain.RepositoryContext{}, apperr.New(apperr.Invalid, fmt.Sprintf("无效的目标分支名 %q", branch))
	}

	// 1. Match by explicit repositoryId inside the same project.
	if repoID := strings.TrimSpace(spec.RepositoryID); repoID != "" {
		repoDef, ok := e.repo.Repository(repoID)
		if !ok || (projectID != "" && repoDef.ProjectID != projectID) {
			return domain.RepositoryContext{}, apperr.New(apperr.Invalid, fmt.Sprintf("仓库 %q 不存在或不属于当前项目", repoID))
		}
		return repositoryContextFromDefinition(repoDef, branch, spec.ReadOnly), nil
	}

	// 2. Build/validate candidate URL from CloneURL or Project path.
	rawURL := strings.TrimSpace(spec.CloneURL)
	projectPath := strings.Trim(strings.TrimSpace(spec.Project), "/")
	if rawURL == "" {
		if projectPath == "" {
			return domain.RepositoryContext{}, apperr.New(apperr.Invalid, "候选仓库必须提供 repositoryId、project 或 cloneUrl")
		}
		if !strings.Contains(projectPath, "/") {
			projectPath = trusted.Namespace + "/" + projectPath
		}
		rawURL, _ = buildRepoURLFromOrigin(entry, trusted, projectPath)
	}
	candidateOrigin, err := parseTrustedRepoOrigin(rawURL)
	if err != nil {
		return domain.RepositoryContext{}, apperr.New(apperr.Invalid, fmt.Sprintf("候选仓库地址无效: %v", err))
	}
	candidateKey := normalizeRepoKey(rawURL)

	// 3. Prefer matching an already-registered repository in the same project.
	var fallbackMatch *domain.Repository
	for _, existing := range e.repo.Repositories() {
		if projectID != "" && existing.ProjectID != projectID {
			continue
		}
		if normalizeRepoKey(existing.CloneURL) != candidateKey {
			continue
		}
		if strings.TrimSpace(existing.DefaultBranch) == branch {
			return repositoryContextFromDefinition(existing, branch, spec.ReadOnly), nil
		}
		if fallbackMatch == nil {
			cp := existing
			fallbackMatch = &cp
		}
	}
	if fallbackMatch != nil {
		return repositoryContextFromDefinition(*fallbackMatch, branch, spec.ReadOnly), nil
	}

	// 4. Unregistered repository: enforce strict trusted host + org namespace check.
	if !isSameTrustedRepoOrigin(trusted, candidateOrigin) {
		return domain.RepositoryContext{}, apperr.New(apperr.Forbidden,
			fmt.Sprintf("拒绝登记域外仓库 %q：仅允许与入口仓同属受信任主机 %s 及组织 %s 下的仓库",
				domain.StripURLCredentials(rawURL), trusted.Host, trusted.Namespace))
	}

	cloneURL, webURL := buildRepoURLFromOrigin(entry, trusted, candidateOrigin.Project)
	provider := entry.Provider
	if provider == "" {
		provider = domain.RepositoryProviderHTTPS
	}
	now := time.Now().UTC()
	newRepo := domain.Repository{
		ID:            dynamicRepoID(candidateOrigin.RepoSlug, branch),
		ProjectID:     projectID,
		Provider:      provider,
		Name:          fmt.Sprintf("%s (%s)", candidateOrigin.RepoSlug, branch),
		WebURL:        webURL,
		CloneURL:      cloneURL,
		DefaultBranch: branch,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if _, exists := e.repo.Repository(newRepo.ID); !exists {
		if err := e.repo.PutRepository(newRepo); err != nil {
			return domain.RepositoryContext{}, fmt.Errorf("auto-register repository %s: %w", newRepo.ID, err)
		}
	}
	return repositoryContextFromDefinition(newRepo, branch, spec.ReadOnly), nil
}

func repositoryContextFromDefinition(def domain.Repository, baseBranch string, readOnly bool) domain.RepositoryContext {
	branch := strings.TrimSpace(baseBranch)
	if branch == "" {
		branch = strings.TrimSpace(def.DefaultBranch)
	}
	return domain.RepositoryContext{
		RepositoryID:       def.ID,
		Provider:           def.Provider,
		Name:               def.Name,
		GongfengProjectID:  def.GongfengProjectID,
		WebURL:             def.WebURL,
		CloneURL:           def.CloneURL,
		BaseBranch:         branch,
		DefaultBranch:      def.DefaultBranch,
		IntegrateBranch:    def.IntegrateBranch,
		LocalPath:          def.LocalPath,
		PipelineProjectID:  def.PipelineProjectID,
		PipelineDefID:      def.PipelineDefID,
		PipelineURLPattern: def.PipelineURLPattern,
		ReadOnly:           readOnly,
	}
}

func (e *Engine) loadProposedRepositoryScope(r domain.Run, artifactName string) []domain.RepositoryScopeEntry {
	name := strings.TrimSpace(artifactName)
	if name == "" {
		name = DefaultRepositoryScopeArtifactName
	}
	artifacts := currentNodeArtifacts(r)
	for i := len(artifacts) - 1; i >= 0; i-- {
		art := artifacts[i]
		if art.Name != name {
			continue
		}
		content := art.Content
		if content == "" && e.repo != nil {
			if stored, ok := e.repo.Artifact(r.ID, art.ID); ok {
				content = stored.Content
			}
		}
		if strings.TrimSpace(content) == "" {
			continue
		}
		var payload domain.RepositoryScopeArtifact
		if err := json.Unmarshal([]byte(content), &payload); err == nil && len(payload.Repositories) > 0 {
			return payload.Repositories
		}
		var list []domain.RepositoryScopeEntry
		if err := json.Unmarshal([]byte(content), &list); err == nil && len(list) > 0 {
			return list
		}
	}
	return nil
}

func (e *Engine) effectiveDynamicWorkBranch(r domain.Run) string {
	if wb := strings.TrimSpace(r.ExecutionContext.DynamicWorkBranch); wb != "" {
		return wb
	}
	for _, rc := range r.RepositoryContexts() {
		if wb := strings.TrimSpace(rc.WorkBranch); wb != "" {
			return wb
		}
	}
	return defaultWorkBranch(r.ExecutionContext.IssueNumber, r.ExecutionContext.IssueID, r.CreatedAt)
}

func (e *Engine) applyDynamicRepositoryFreeze(r *domain.Run, nodeID string, nodeDef *domain.WorkflowNode, explicit []domain.RepositoryScopeEntry) (bool, error) {
	if !r.IsDynamicRepositories() {
		return false, nil
	}
	shouldFreeze := (nodeDef != nil && nodeDef.FreezeRepositories) ||
		(len(explicit) > 0 && r.RepositoryBindingState() == domain.RepositoryBindingProvisional)
	if !shouldFreeze {
		return false, nil
	}
	scope := explicit
	if len(scope) == 0 {
		artName := ""
		if nodeDef != nil {
			artName = nodeDef.RepositoryScopeArtifact
		}
		scope = e.loadProposedRepositoryScope(*r, artName)
	}
	if len(scope) == 0 {
		return false, apperr.New(apperr.Invalid, "动态定仓审批节点缺少待冻结仓库清单，请在审批卡选择仓库或由上游产出 repository-scope 产物")
	}

	entry, trusted, err := e.entryRepositoryForRun(*r)
	if err != nil {
		return false, err
	}
	workBranch := e.effectiveDynamicWorkBranch(*r)
	existingByKey := map[string]domain.RepositoryContext{}
	for _, rc := range r.RepositoryContexts() {
		existingByKey[normalizeRepoKey(rc.CloneURL)] = rc
	}

	merged := make([]domain.RepositoryContext, 0, len(scope)+1)
	seen := map[string]int{}
	entryKey := normalizeRepoKey(entry.CloneURL)

	for _, item := range scope {
		resolved, err := e.resolveDynamicRepository(*r, entry, trusted, item)
		if err != nil {
			return false, err
		}
		key := normalizeRepoKey(resolved.CloneURL)
		if prev, ok := existingByKey[key]; ok && strings.TrimSpace(prev.WorkspaceDir) != "" {
			resolved.WorkspaceDir = prev.WorkspaceDir
		}
		resolved.BindingSource = domain.RepositoryBindingSourceApprovalFreeze
		resolved.AddedByNodeID = nodeID
		resolved.Reason = strings.TrimSpace(item.Reason)
		if !resolved.ReadOnly {
			resolved.WorkBranch = workBranch
		} else {
			resolved.WorkBranch = ""
		}
		if idx, dup := seen[key]; dup {
			// If duplicated in input, writable wins over readOnly.
			if merged[idx].ReadOnly && !resolved.ReadOnly {
				merged[idx] = resolved
			}
			continue
		}
		seen[key] = len(merged)
		merged = append(merged, resolved)
	}

	// Keep the entry repository in the workspace (as read-only reference) when not
	// explicitly selected for writes so architecture/contract checks remain available.
	if _, hasEntry := seen[entryKey]; !hasEntry {
		entryCopy := entry
		entryCopy.ReadOnly = true
		entryCopy.WorkBranch = ""
		if entryCopy.BindingSource == "" {
			entryCopy.BindingSource = domain.RepositoryBindingSourceInitial
		}
		merged = append([]domain.RepositoryContext{entryCopy}, merged...)
	}

	assignDynamicWorkspaceDirs(r.RepositoryContexts(), merged)

	r.Repositories = merged
	if len(merged) > 0 {
		r.Repository = merged[0]
	}
	r.ExecutionContext.RepositoryBindingState = domain.RepositoryBindingFrozen
	r.ExecutionContext.DynamicWorkBranch = workBranch

	if body, err := json.MarshalIndent(map[string]any{
		"bindingState": domain.RepositoryBindingFrozen,
		"workBranch":   workBranch,
		"frozenByNode": nodeID,
		"repositories": merged,
	}, "", "  "); err == nil {
		attempt := 1
		if nr := r.Nodes[nodeID]; nr != nil && nr.Attempt > 0 {
			attempt = nr.Attempt
		}
		appendArtifact(r, nodeID, attempt, "frozen-repositories", "frozen-repositories.json", "application/json", append(body, '\n'))
	}
	names := make([]string, 0, len(merged))
	for _, rc := range merged {
		mode := "可写"
		if rc.ReadOnly {
			mode = "只读"
		}
		names = append(names, fmt.Sprintf("%s(%s@%s)", rc.Name, mode, rc.BaseBranch))
	}
	msg := "已冻结本轮仓库清单：" + strings.Join(names, "、")
	e.event(r, nodeID, "run.repositories.frozen", msg)
	appendControlTelemetry(r, nodeID, "run.repositories.frozen", msg)
	return true, nil
}

// ApproveWithRepositories approves a waiting gate and, when the node freezes
// dynamic repositories, atomically resolves, registers (within trusted org),
// and freezes run.Repositories before resuming downstream nodes.
func (e *Engine) ApproveWithRepositories(runID, nodeID, humanContext string, scope []domain.RepositoryScopeEntry, expected ...NodeExpectation) error {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	r, ok := e.repo.RunState(runID)
	if !ok {
		return fmt.Errorf("run not found")
	}
	lang := locale.Language(r.ExecutionContext.Language)
	if e.executes() && e.workspaceBlocked(r) {
		return fmt.Errorf(lang.Text("run %s 的工作区绑定在 %s:%s，请在绑定实例上审批（或清理该 run 的 workspace 绑定后重试）", "Run %s has its workspace bound to %s:%s. Approve it on that instance, or clear its workspace binding and retry."), runID, r.WorkspaceHost, r.WorkspaceRoot)
	}
	if e.executes() {
		var err error
		r, err = e.acquireLease(r)
		if err != nil {
			return err
		}
	}
	if err := checkNodeExpectation(r, expected); err != nil {
		return err
	}
	if err := forbidClosedGongfengIssue(e.repo, r); err != nil {
		return err
	}
	n := r.Nodes[nodeID]
	if n == nil || n.Status != "waiting_approval" || (!r.AcceptsApproval() && !stalePauseAtGate(r, n)) {
		return fmt.Errorf("node is not waiting for approval")
	}
	if n.RecoveryKind() != "" || n.AwaitingRetryDecision() {
		return fmt.Errorf("%s", lang.Text("节点执行失败，请先恢复执行", "This step failed; recover the run before approving."))
	}
	wf := workflowForRun(e.repo, r)
	var definition *domain.WorkflowNode
	for i := range wf.Nodes {
		if wf.Nodes[i].ID == nodeID {
			definition = &wf.Nodes[i]
			break
		}
	}
	if _, err := e.applyDynamicRepositoryFreeze(&r, nodeID, definition, scope); err != nil {
		return err
	}
	var routeDecision *domain.RouteDecision
	if n.GateResult != nil {
		if n.RouteDecision != nil {
			routeDecision = n.RouteDecision
		} else {
			if definition == nil {
				return fmt.Errorf("approval node definition not found")
			}
			var err error
			routeDecision, err = e.decideNodeRoute(context.Background(), r.ID, wf, *definition, n.GateResult.Route, routingArtifactsForNode(r, nodeID))
			if err != nil {
				return err
			}
		}
	}
	n.Status = "succeeded"
	n.RouteDecision = routeDecision
	n.FinishedAt = time.Now().UTC()
	note := recordHumanContext(&r, nodeID, lang.Text("人工批准继续", "Approved to continue"), humanContext)
	decision := "# Approval\n\nApproved by a human gate.\n"
	if note != "" {
		decision += "\n" + note + "\n"
	}
	appendArtifact(&r, nodeID, n.Attempt, "decision", "decision.md", "text/markdown", []byte(decision))
	approvedMsg := lang.Text("人工门禁已通过", "Human approval passed")
	e.event(&r, nodeID, "gate.approved", approvedMsg)
	appendControlTelemetry(&r, nodeID, "gate.approved", approvedMsg)
	if routeDecision != nil {
		e.event(&r, nodeID, "route.decided", fmt.Sprintf(lang.Text("人工批准路由：%v", "Approved route: %v"), routeDecision.Values))
	}
	r.Status = "running"
	return e.persistControlDecision(runID, r, true)
}

// ExpandRunRepositories appends additional same-organization repositories to an
// already-frozen dynamic-repository run during downstream execution. Existing
// frozen repositories are never removed or downgraded, and every addition is
// recorded for final delivery approval review.
func (e *Engine) ExpandRunRepositories(runID, nodeID string, entries []domain.RepositoryScopeEntry) (domain.Run, []domain.RepositoryContext, error) {
	if len(entries) == 0 {
		return domain.Run{}, nil, apperr.New(apperr.Invalid, "repositories 不能为空")
	}
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	r, ok := e.repo.RunState(runID)
	if !ok {
		return domain.Run{}, nil, apperr.New(apperr.NotFound, "run not found")
	}
	if !r.IsDynamicRepositories() {
		return domain.Run{}, nil, apperr.New(apperr.Conflict, "该运行未启用动态仓库模式，不支持运行期追加仓库")
	}
	if r.RepositoryBindingState() != domain.RepositoryBindingFrozen {
		return domain.Run{}, nil, apperr.New(apperr.Conflict, "仓库尚未在审批节点完成首次冻结，不能提前执行运行期追加")
	}
	if domain.TerminalRunStatus(r.Status) || r.CancelRequested {
		return domain.Run{}, nil, apperr.New(apperr.Conflict, "运行已终态或已请求取消，无法追加仓库")
	}

	entry, trusted, err := e.entryRepositoryForRun(r)
	if err != nil {
		return domain.Run{}, nil, err
	}
	workBranch := e.effectiveDynamicWorkBranch(r)
	current := append([]domain.RepositoryContext(nil), r.RepositoryContexts()...)
	indexByKey := map[string]int{}
	for i, rc := range current {
		indexByKey[normalizeRepoKey(rc.CloneURL)] = i
	}

	var added []domain.RepositoryContext
	for _, spec := range entries {
		resolved, err := e.resolveDynamicRepository(r, entry, trusted, spec)
		if err != nil {
			return domain.Run{}, nil, err
		}
		// Enforce trusted host + org even if matched to an existing project repo on runtime expand.
		candOrigin, err := parseTrustedRepoOrigin(resolved.CloneURL)
		if err != nil || !isSameTrustedRepoOrigin(trusted, candOrigin) {
			return domain.Run{}, nil, apperr.New(apperr.Forbidden,
				fmt.Sprintf("运行期自动追加仅允许与入口仓同属 %s/%s 的仓库", trusted.Host, trusted.Namespace))
		}
		key := normalizeRepoKey(resolved.CloneURL)
		if idx, exists := indexByKey[key]; exists {
			// Append-only: never downgrade writable -> readOnly; allow readOnly -> writable upgrade.
			if current[idx].ReadOnly && !resolved.ReadOnly {
				current[idx].ReadOnly = false
				current[idx].WorkBranch = workBranch
				current[idx].BindingSource = domain.RepositoryBindingSourceRuntimeExpanded
				current[idx].AddedByNodeID = strings.TrimSpace(nodeID)
				if reason := strings.TrimSpace(spec.Reason); reason != "" {
					current[idx].Reason = reason
				}
				added = append(added, current[idx])
			}
			continue
		}
		resolved.BindingSource = domain.RepositoryBindingSourceRuntimeExpanded
		resolved.AddedByNodeID = strings.TrimSpace(nodeID)
		resolved.Reason = strings.TrimSpace(spec.Reason)
		if !resolved.ReadOnly {
			resolved.WorkBranch = workBranch
		}
		indexByKey[key] = len(current)
		current = append(current, resolved)
		added = append(added, resolved)
	}

	if len(added) == 0 {
		return r, nil, nil
	}
	assignDynamicWorkspaceDirs(r.RepositoryContexts(), current)
	// Refresh WorkspaceDir values on returned added slice.
	for i := range added {
		if idx, ok := indexByKey[normalizeRepoKey(added[i].CloneURL)]; ok {
			added[i] = current[idx]
		}
	}
	r.Repositories = current
	if len(current) > 0 && r.Repository.IsZero() {
		r.Repository = current[0]
	}

	labels := make([]string, 0, len(added))
	for _, rc := range added {
		labels = append(labels, fmt.Sprintf("%s(@%s -> ./%s)", rc.Name, rc.BaseBranch, rc.WorkspaceDir))
	}
	msg := "运行期受控追加同组织仓库：" + strings.Join(labels, "、")
	e.event(&r, strings.TrimSpace(nodeID), "run.repositories.expanded", msg)
	appendControlTelemetry(&r, strings.TrimSpace(nodeID), "run.repositories.expanded", msg)

	if err := e.repo.PutRunAtRevision(r, r.Revision); err != nil {
		return domain.Run{}, nil, err
	}
	e.notifyRunControl(r.ID)
	return r, added, nil
}

// RunRepositoryScope returns the live dynamic repository state and proposed
// candidate list for UI approval and delivery cards.
func (e *Engine) RunRepositoryScope(runID string) (RunRepositoryScopeSnapshot, error) {
	r, ok := e.repo.RunState(runID)
	if !ok {
		return RunRepositoryScopeSnapshot{}, apperr.New(apperr.NotFound, "run not found")
	}
	snap := RunRepositoryScopeSnapshot{
		Dynamic:      r.IsDynamicRepositories(),
		BindingState: r.RepositoryBindingState(),
		WorkBranch:   r.ExecutionContext.DynamicWorkBranch,
		Repositories: r.RepositoryContexts(),
		Expanded:     r.RuntimeExpandedRepositories(),
	}
	if _, origin, err := e.entryRepositoryForRun(r); err == nil {
		snap.TrustedHost = origin.Host
		snap.TrustedOrg = origin.Namespace
	}
	artName := DefaultRepositoryScopeArtifactName
	for _, n := range r.WorkflowSnapshot.Nodes {
		if n.FreezeRepositories && strings.TrimSpace(n.RepositoryScopeArtifact) != "" {
			artName = strings.TrimSpace(n.RepositoryScopeArtifact)
			break
		}
	}
	snap.ArtifactName = artName
	if snap.Dynamic {
		snap.Proposed = e.loadProposedRepositoryScope(r, artName)
	}
	return snap, nil
}

func renderDynamicRepositoryContext(run domain.Run, lang locale.Language) string {
	repos := run.RepositoryContexts()
	state := run.RepositoryBindingState()
	var b strings.Builder
	if state == domain.RepositoryBindingProvisional {
		b.WriteString(lang.Text(
			"\n\n## 动态仓库上下文（调查态 · 尚未冻结）\n\n本流程启用了**先分析、后冻结仓库**模式。以下入口仓库当前仅作为只读调查起点，尚未锁定本次代码修改范围；请在方案分析阶段识别全部受影响仓库，并产出 `repository-scope.json`（格式 `{\"repositories\":[{\"project\":\"<group>/<repo>\",\"baseBranch\":\"<branch>\",\"readOnly\":false,\"reason\":\"...\"}]}`），待人工审批节点确认后再由平台正式冻结与检出工作树：\n",
			"\n\n## Dynamic repository context (provisional · discovery only)\n\nThis workflow uses **discovery-first dynamic repository freezing**. The entry repository below is checked out read-only as a discovery starting point; write scope is not frozen yet. Identify every affected repository and emit `repository-scope.json` (`{\"repositories\":[{\"project\":\"<group>/<repo>\",\"baseBranch\":\"<branch>\",\"readOnly\":false,\"reason\":\"...\"}]}`) for human freeze confirmation at the approval gate:\n",
		))
	} else {
		b.WriteString(lang.Text(
			"\n\n## 动态仓库上下文（已冻结 · 平级工作树）\n\n以下仓库已由平台正式冻结并平级检出至工作区子目录；LOOP 交付物放在工作区根目录，各仓源码改动必须写入各自目录：\n",
			"\n\n## Dynamic repository context (frozen · side-by-side checkouts)\n\nThe repositories below are frozen and checked out side-by-side under the workspace root; LOOP deliverables stay at the workspace root and code changes belong inside each repository directory:\n",
		))
	}
	for _, rc := range repos {
		dir := rc.WorkspaceDir
		if dir == "" {
			dir = "."
		}
		mode := lang.Text("可写", "writable")
		if rc.ReadOnly {
			mode = lang.Text("只读", "read-only")
		}
		extra := ""
		if rc.BindingSource == domain.RepositoryBindingSourceRuntimeExpanded {
			extra = lang.Text("（审批后运行期追加）", " (runtime-expanded after approval)")
		}
		b.WriteString(fmt.Sprintf("\n- repository: %s [%s]%s\n  - provider: %s\n  - base branch: %s\n  - clone URL: %s\n  - local directory: ./%s",
			rc.Name, mode, extra, rc.Provider, repositoryBaseBranch(rc), domain.StripURLCredentials(rc.CloneURL), dir))
		if !rc.ReadOnly && strings.TrimSpace(rc.WorkBranch) != "" {
			b.WriteString(fmt.Sprintf("\n  - work branch: %s (target branch for MR/PR: %s)", rc.WorkBranch, repositoryBaseBranch(rc)))
		}
	}
	if state == domain.RepositoryBindingFrozen {
		b.WriteString(lang.Text(
			"\n- 若实施或审查中途发现遗漏了同受信任组织下的其他仓库，可通过平台接口 `POST /api/runs/"+run.ID+"/repositories/expand`（只增不减、自动审计并在终审卡高亮）受控追加，严禁擅自写入未受管目录。",
			"\n- If downstream work discovers a missed repository in the same trusted Git organization, append it via `POST /api/runs/"+run.ID+"/repositories/expand` (append-only, audited and highlighted on delivery approval).",
		))
	}
	b.WriteString("\n- LOOP deliverables stay at the workspace root; do not write to host absolute paths.")
	return b.String()
}
