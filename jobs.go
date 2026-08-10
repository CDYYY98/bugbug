package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type JoinConfig struct {
	WorkspaceID      string
	ProxyIDs         []int64
	Concurrency      int
	Mode             string // "batch" (default) | "barrier"
	WaitMember       bool
	MemberTimeout    time.Duration
	RetryAttempts    int
	AssignmentOffset int
	Country          string
	MaxSIDAttempts   int
	FireUnwarmed     bool
}

const (
	joinModeBatch   = "batch"
	joinModeBarrier = "barrier"
	maxBarrierShots = 1000
)

type TeamAuthConfig struct {
	WorkspaceID string
	Concurrency int
	Retries     int
}

type SeatChangeConfig struct {
	WorkspaceID string
	Concurrency int
	BatchDelay  time.Duration
}

type Sub2Document struct {
	Accounts   []json.RawMessage `json:"accounts"`
	ExportedAt string            `json:"exported_at"`
	Proxies    []any             `json:"proxies"`
}
type JobManager struct {
	store            *Store
	mu               sync.Mutex
	active           map[string]context.CancelFunc
	workspaceBaseURL string
}

func NewJobManager(store *Store) *JobManager {
	return newJobManagerWithBaseURL(store, "https://chatgpt.com")
}

func newJobManagerWithBaseURL(store *Store, baseURL string) *JobManager {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://chatgpt.com"
	}
	return &JobManager{store: store, active: map[string]context.CancelFunc{}, workspaceBaseURL: strings.TrimRight(baseURL, "/")}
}

func (m *JobManager) CreateJoinJob(ctx context.Context, accountIDs []int64, config JoinConfig) (Job, error) {
	mode := normalizeJoinMode(config.Mode)
	config.Mode = mode
	if mode == joinModeBarrier {
		config.WaitMember = false
		config.RetryAttempts = 0
		if config.Concurrency < 1 {
			config.Concurrency = 1
		}
		if config.Concurrency > maxBarrierShots {
			config.Concurrency = maxBarrierShots
		}
	}
	name := fmt.Sprintf("空间申请 · %d 个账号", len(accountIDs))
	if mode == joinModeBarrier {
		name = fmt.Sprintf("齐射申请 · %d 枪 / 并发上限 %d", len(accountIDs), config.Concurrency)
	}
	job := Job{
		ID:          newJobID(),
		Kind:        "join",
		Name:        name,
		OutputDir:   "Redis · join results",
		Status:      "queued",
		StatusLabel: statusLabel("queued"),
		CreatedAt:   nowISO(),
	}
	if err := m.store.CreateJob(ctx, job); err != nil {
		return Job{}, err
	}
	jobCtx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	m.active[job.ID] = cancel
	m.mu.Unlock()
	if mode == joinModeBarrier {
		go m.runBarrierJoinJob(jobCtx, job, accountIDs, config)
	} else {
		go m.runJoinJob(jobCtx, job, accountIDs, config)
	}
	return job, nil
}

func (m *JobManager) CreateTeamAuthJob(ctx context.Context, accountIDs []int64, config TeamAuthConfig) (Job, error) {
	accounts, err := m.store.AccountsByIDs(ctx, accountIDs)
	if err != nil {
		return Job{}, err
	}
	if len(accounts) == 0 {
		return Job{}, errors.New("没有可授权的账号")
	}
	credentials := make([]MailCredential, 0, len(accounts))
	for _, account := range accounts {
		credential, err := m.store.GetMailCredential(ctx, account.Email)
		if errors.Is(err, ErrNotFound) {
			return Job{}, fmt.Errorf("账号未匹配邮箱令牌: %s", account.Email)
		}
		if err != nil {
			return Job{}, err
		}
		credentials = append(credentials, credential)
	}

	projectDir, err := os.Getwd()
	if err != nil {
		return Job{}, err
	}
	jobID := newTypedJobID("team-auth")
	outputDir := filepath.Join(projectDir, "runs", "go", "team-auth", jobID)
	if err := os.MkdirAll(outputDir, 0o700); err != nil {
		return Job{}, err
	}
	job := Job{
		ID:          jobID,
		Kind:        "team_auth",
		Name:        fmt.Sprintf("Team 授权 · %d 个账号", len(accounts)),
		OutputDir:   filepath.Join(outputDir, "team-sub2.json"),
		Status:      "queued",
		StatusLabel: statusLabel("queued"),
		CreatedAt:   nowISO(),
	}
	if err := m.store.CreateJob(ctx, job); err != nil {
		return Job{}, err
	}
	jobCtx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	m.active[job.ID] = cancel
	m.mu.Unlock()
	go m.runTeamAuthJob(jobCtx, job, projectDir, accounts, credentials, config)
	return job, nil
}

func (m *JobManager) CreateSeatChangeJob(ctx context.Context, parentID int64, config SeatChangeConfig) (Job, error) {
	parent, err := m.store.ParentAccountByID(ctx, parentID)
	if err != nil {
		return Job{}, err
	}
	job := Job{
		ID:          newTypedJobID("seat-change"),
		Kind:        "seat_change",
		Name:        "批量改为 ChatGPT 席位 · " + parent.Email,
		OutputDir:   "Redis · seat change log",
		Status:      "queued",
		StatusLabel: statusLabel("queued"),
		CreatedAt:   nowISO(),
	}
	if err := m.store.CreateJob(ctx, job); err != nil {
		return Job{}, err
	}
	jobCtx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	m.active[job.ID] = cancel
	m.mu.Unlock()
	go m.runSeatChangeJob(jobCtx, job, parent, config)
	return job, nil
}

func (m *JobManager) runSeatChangeJob(ctx context.Context, job Job, parent ParentAccount, config SeatChangeConfig) {
	defer func() {
		m.mu.Lock()
		delete(m.active, job.ID)
		m.mu.Unlock()
	}()
	started := nowISO()
	job.StartedAt = &started
	job.Status = "running"
	job.StatusLabel = statusLabel(job.Status)
	_ = m.store.UpdateJob(context.Background(), job)
	m.log(job.ID, fmt.Sprintf("读取 Workspace %s 成员，目标席位类型 default (ChatGPT)", config.WorkspaceID))

	httpClient, err := NewHTTPClient("")
	if err != nil {
		m.finish(job, "failed", -1, err.Error())
		return
	}
	client := WorkspaceClient{BaseURL: "https://chatgpt.com", HTTP: httpClient}
	deviceID := randomDeviceID()
	users, err := client.ListWorkspaceUsers(ctx, config.WorkspaceID, parent.Token, deviceID)
	if err != nil {
		m.finish(job, "failed", 1, "读取 Workspace 成员失败: "+err.Error())
		return
	}
	toChange := make([]WorkspaceUser, 0, len(users))
	for _, user := range users {
		if user.ID != "" && user.SeatType == "usage_based" {
			toChange = append(toChange, user)
		}
	}
	m.log(job.ID, fmt.Sprintf("扫描完成：总成员 %d，待转换 usage_based → default %d", len(users), len(toChange)))
	if len(toChange) == 0 {
		m.finish(job, "succeeded", 0, "没有需要转换的 Codex 席位")
		return
	}

	concurrency := config.Concurrency
	if concurrency < 1 {
		concurrency = 20
	}
	if concurrency > len(toChange) {
		concurrency = len(toChange)
	}
	if config.BatchDelay < 0 {
		config.BatchDelay = 0
	}
	succeeded, failed, processed := 0, 0, 0
	type seatResult struct {
		user WorkspaceUser
		err  error
	}
	for start := 0; start < len(toChange); start += concurrency {
		if ctx.Err() != nil {
			m.finish(job, "cancelled", 130, fmt.Sprintf("任务已取消：成功 %d，失败 %d", succeeded, failed))
			return
		}
		end := min(start+concurrency, len(toChange))
		results := make(chan seatResult, end-start)
		var group sync.WaitGroup
		for _, user := range toChange[start:end] {
			group.Add(1)
			go func(user WorkspaceUser) {
				defer group.Done()
				err := client.SetWorkspaceUserSeatType(ctx, config.WorkspaceID, user, "default", parent.Token, deviceID)
				results <- seatResult{user: user, err: err}
			}(user)
		}
		group.Wait()
		close(results)
		for result := range results {
			processed++
			if result.err == nil {
				succeeded++
			} else {
				failed++
				m.log(job.ID, fmt.Sprintf("失败 · %s · %s", result.user.Email, shortError(result.err)))
			}
		}
		m.log(job.ID, fmt.Sprintf("进度 %d/%d · 成功 %d · 失败 %d", processed, len(toChange), succeeded, failed))
		if end < len(toChange) && config.BatchDelay > 0 {
			select {
			case <-ctx.Done():
				m.finish(job, "cancelled", 130, fmt.Sprintf("任务已取消：成功 %d，失败 %d", succeeded, failed))
				return
			case <-time.After(config.BatchDelay):
			}
		}
	}
	if failed > 0 {
		m.finish(job, "failed", 1, fmt.Sprintf("席位转换完成：成功 %d，失败 %d", succeeded, failed))
		return
	}
	m.finish(job, "succeeded", 0, fmt.Sprintf("席位转换完成：成功 %d，失败 0", succeeded))
}

func (m *JobManager) runTeamAuthJob(
	ctx context.Context,
	job Job,
	projectDir string,
	accounts []Account,
	credentials []MailCredential,
	config TeamAuthConfig,
) {
	defer func() {
		m.mu.Lock()
		delete(m.active, job.ID)
		m.mu.Unlock()
	}()
	started := nowISO()
	job.StartedAt = &started
	job.Status = "running"
	job.StatusLabel = statusLabel(job.Status)
	_ = m.store.UpdateJob(context.Background(), job)
	m.log(job.ID, fmt.Sprintf("准备 %d 个已匹配邮箱令牌的账号，目标 Team %s", len(accounts), config.WorkspaceID))

	pythonPath, err := exec.LookPath("python")
	if err != nil {
		m.finish(job, "failed", -1, "未找到 Python 可执行文件")
		return
	}
	authDir := filepath.Join(filepath.Dir(job.OutputDir), "accounts")
	args := []string{
		"-u", filepath.Join(projectDir, "codex_protocol_login.py"),
		"--mail-credentials-stdin",
		"--out-dir", authDir,
		"--team-workspace-id", config.WorkspaceID,
		"--sub2-out", job.OutputDir,
		"--concurrency", strconv.Itoa(config.Concurrency),
		"--retries", strconv.Itoa(config.Retries),
	}
	command := exec.CommandContext(ctx, pythonPath, args...)
	command.Dir = projectDir
	command.Env = append(os.Environ(), "PYTHONIOENCODING=utf-8", "PYTHONUNBUFFERED=1")
	command.Stdin = strings.NewReader(mailCredentialPayload(credentials))
	stdout, err := command.StdoutPipe()
	if err != nil {
		m.finish(job, "failed", -1, err.Error())
		return
	}
	stderr, err := command.StderrPipe()
	if err != nil {
		m.finish(job, "failed", -1, err.Error())
		return
	}
	if err := command.Start(); err != nil {
		m.finish(job, "failed", -1, "启动 Team 授权进程失败: "+err.Error())
		return
	}

	var scanners sync.WaitGroup
	scanners.Add(2)
	go m.pipeJobLogs(job.ID, stdout, &scanners)
	go m.pipeJobLogs(job.ID, stderr, &scanners)
	err = command.Wait()
	scanners.Wait()
	if ctx.Err() != nil {
		m.finish(job, "cancelled", 130, "Team 授权任务已取消")
		return
	}
	if err != nil {
		exitCode := 1
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			exitCode = exitError.ExitCode()
		}
		m.finish(job, "failed", exitCode, "Team 授权失败: "+err.Error())
		return
	}
	if _, err := os.Stat(job.OutputDir); err != nil {
		m.finish(job, "failed", 1, "授权进程完成，但没有生成 sub2 文件")
		return
	}
	imported, err := ImportSub2File(context.Background(), m.store, job.OutputDir)
	if err != nil {
		m.finish(job, "failed", 1, "记录授权结果失败: "+err.Error())
		return
	}
	m.log(job.ID, fmt.Sprintf("已将 %d 个授权成功账号写入 Redis", imported))
	m.finish(job, "succeeded", 0, "Team 授权完成，可下载 sub2 文件")
}

func ImportSub2File(ctx context.Context, store *Store, path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	var document Sub2Document
	if err := json.Unmarshal(data, &document); err != nil {
		return 0, fmt.Errorf("解析 sub2 文件失败: %w", err)
	}
	imported := 0
	for index, raw := range document.Accounts {
		var metadata struct {
			Name        string `json:"name"`
			Credentials struct {
				Email       string `json:"email"`
				AccessToken string `json:"access_token"`
			} `json:"credentials"`
		}
		if err := json.Unmarshal(raw, &metadata); err != nil {
			return imported, fmt.Errorf("解析第 %d 个 sub2 账号失败: %w", index+1, err)
		}
		email := strings.TrimSpace(metadata.Credentials.Email)
		if email == "" {
			email = strings.TrimSpace(metadata.Name)
		}
		if !strings.Contains(email, "@") {
			return imported, fmt.Errorf("第 %d 个 sub2 账号缺少邮箱", index+1)
		}
		workspaceID := WorkspaceFromAccessToken(metadata.Credentials.AccessToken)
		if workspaceID == "" {
			return imported, fmt.Errorf("sub2 account %d is missing workspace_id", index+1)
		}
		if err := store.UpsertAuthorizedSub2Account(ctx, workspaceID, email, raw, document.ExportedAt); err != nil {
			return imported, err
		}
		imported++
	}
	return imported, nil
}

func ImportExistingSub2Files(ctx context.Context, store *Store, projectDir string) (int, error) {
	paths, err := filepath.Glob(filepath.Join(projectDir, "runs", "go", "team-auth", "*", "team-sub2.json"))
	if err != nil {
		return 0, err
	}
	total := 0
	for _, path := range paths {
		count, err := ImportSub2File(ctx, store, path)
		if err != nil {
			return total, fmt.Errorf("导入历史 sub2 %s 失败: %w", filepath.Base(filepath.Dir(path)), err)
		}
		total += count
	}
	return total, nil
}

func (m *JobManager) pipeJobLogs(jobID string, reader io.Reader, group *sync.WaitGroup) {
	defer group.Done()
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" {
			m.log(jobID, line)
		}
	}
}

func mailCredentialPayload(credentials []MailCredential) string {
	var builder strings.Builder
	for _, credential := range credentials {
		fields := []string{credential.Email, credential.Password, credential.ClientID, credential.RefreshToken}
		for index := range fields {
			fields[index] = strings.NewReplacer("\r", "", "\n", "").Replace(fields[index])
		}
		builder.WriteString(strings.Join(fields, "----"))
		builder.WriteByte('\n')
	}
	return builder.String()
}

type barrierOutcome struct {
	AccountID    int64
	Email        string
	Status       string
	Error        string
	WarmErr      string
	SendOffsetMs int64
	FireMs       int64
}

type barrierShot struct {
	Account  Account
	ProxyURL string
	DeviceID string
	Client   WorkspaceClient
}

func normalizeJoinMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", joinModeBatch:
		return joinModeBatch
	case joinModeBarrier:
		return joinModeBarrier
	default:
		return joinModeBatch
	}
}

func (m *JobManager) runBarrierJoinJob(ctx context.Context, job Job, accountIDs []int64, config JoinConfig) {
	defer func() {
		m.mu.Lock()
		delete(m.active, job.ID)
		m.mu.Unlock()
	}()

	started := nowISO()
	job.StartedAt = &started
	job.Status = "running"
	job.StatusLabel = statusLabel(job.Status)
	_ = m.store.UpdateJob(context.Background(), job)

	wallStart := time.Now()
	m.log(job.ID, fmt.Sprintf("齐射模式：载入账号，目标空间 %s，并发上限 %d", config.WorkspaceID, config.Concurrency))
	if config.AssignmentOffset > 0 {
		m.log(job.ID, fmt.Sprintf("已应用身份/代理排布偏移 %d", config.AssignmentOffset))
	}

	accounts, err := m.store.AccountsByIDs(ctx, accountIDs)
	if err != nil {
		m.finish(job, "failed", -1, "读取加密 AT 失败: "+err.Error())
		return
	}
	loadedCount := len(accounts)
	accounts, skippedAccounts, err := m.store.FilterAccountsWithoutWorkspaceSuccess(ctx, accounts, config.WorkspaceID)
	if err != nil {
		m.finish(job, "failed", -1, "预热过滤历史结果失败: "+err.Error())
		return
	}
	if len(skippedAccounts) > 0 {
		m.log(job.ID, fmt.Sprintf("预热过滤：%d/%d 个账号在当前 Workspace 已申请成功，已跳过", len(skippedAccounts), loadedCount))
	}
	if len(accounts) == 0 {
		m.finish(job, "succeeded", 0, fmt.Sprintf("预热完成：%d 个账号均已在当前 Workspace 申请成功，无需齐射", loadedCount))
		return
	}

	limit := config.Concurrency
	if limit < 1 {
		limit = 1
	}
	if limit > maxBarrierShots {
		limit = maxBarrierShots
	}
	if limit > len(accounts) {
		limit = len(accounts)
	}
	if limit < len(accounts) {
		m.log(job.ID, fmt.Sprintf("并发上限截断：待申请 %d → 齐射 %d", len(accounts), limit))
		accounts = accounts[:limit]
	}

	proxies, err := m.store.ProxiesByIDs(ctx, config.ProxyIDs)
	if err != nil {
		m.finish(job, "failed", -1, "读取加密代理失败: "+err.Error())
		return
	}

	seeds := make([]ProxySeed, 0, len(proxies))
	for _, proxy := range proxies {
		seed, err := ParseProxySeedEntry(proxy)
		if err != nil {
			m.log(job.ID, fmt.Sprintf("跳过无效代理 seed #%d: %s", proxy.ID, shortError(err)))
			continue
		}
		seeds = append(seeds, seed)
	}
	if len(proxies) > 0 && len(seeds) == 0 {
		m.finish(job, "failed", -1, "未载入可用代理 seed")
		return
	}

	country := normalizeProxyRegion(config.Country, "JP")
	maxSIDAttempts := config.MaxSIDAttempts
	if maxSIDAttempts < 1 {
		maxSIDAttempts = 5
	}
	if maxSIDAttempts > 20 {
		maxSIDAttempts = 20
	}

	outcomes := make([]barrierOutcome, len(accounts))
	type fireItem struct {
		Index int
		Shot  barrierShot
	}
	fireSet := make([]fireItem, 0, len(accounts))
	warmErrs := make([]string, len(accounts))
	warmStart := time.Now()
	m.log(job.ID, fmt.Sprintf("开始 seed/SID 探针+连接预热：%d 条链路，country=%s，max_sid_attempts=%d", len(accounts), country, maxSIDAttempts))

	var warmGroup sync.WaitGroup
	var fireMu sync.Mutex
	for i, account := range accounts {
		warmGroup.Add(1)
		go func(i int, account Account) {
			defer warmGroup.Done()
			deviceID := randomDeviceID()
			var lastErr error

			if len(seeds) == 0 {
				httpClient, err := NewBarrierHTTPClient("")
				if err == nil {
					_, err = ProbeChatGPTSurface(ctx, httpClient, m.workspaceBaseURL, deviceID)
				}
				if err == nil {
					err = WarmHTTPClient(ctx, httpClient, m.workspaceBaseURL)
				}
				if err != nil {
					lastErr = err
				} else {
					fireMu.Lock()
					fireSet = append(fireSet, fireItem{Index: i, Shot: barrierShot{Account: account, DeviceID: deviceID, Client: WorkspaceClient{BaseURL: m.workspaceBaseURL, HTTP: httpClient}}})
					fireMu.Unlock()
					return
				}
			} else {
				start := i % len(seeds)
				for seedOffset := 0; seedOffset < len(seeds); seedOffset++ {
					seed := seeds[(start+seedOffset)%len(seeds)]
					for attempt := 1; attempt <= maxSIDAttempts; attempt++ {
						select {
						case <-ctx.Done():
							lastErr = ctx.Err()
							break
						default:
						}
						session, err := BuildProxySession(seed, country, 10)
						if err != nil {
							lastErr = err
							continue
						}
						httpClient, err := NewBarrierHTTPClient(session.URL)
						if err == nil {
							_, err = ProbeChatGPTSurface(ctx, httpClient, m.workspaceBaseURL, deviceID)
						}
						if err == nil {
							err = WarmHTTPClient(ctx, httpClient, m.workspaceBaseURL)
						}
						if err != nil {
							lastErr = fmt.Errorf("seed #%d sid attempt %d: %w", seed.ID, attempt, err)
							continue
						}
						fireMu.Lock()
						fireSet = append(fireSet, fireItem{Index: i, Shot: barrierShot{Account: account, ProxyURL: session.URL, DeviceID: deviceID, Client: WorkspaceClient{BaseURL: m.workspaceBaseURL, HTTP: httpClient}}})
						fireMu.Unlock()
						return
					}
				}
			}

			msg := shortError(lastErr)
			if msg == "" {
				msg = "warm_failed"
			}
			warmErrs[i] = msg
			outcomes[i] = barrierOutcome{AccountID: account.ID, Email: account.Email, Status: "failed", Error: "warm_failed: " + msg, WarmErr: msg}
		}(i, account)
	}
	warmGroup.Wait()
	if ctx.Err() != nil {
		m.finish(job, "cancelled", 130, "齐射任务在预热阶段取消")
		return
	}
	warmFail := 0
	for _, msg := range warmErrs {
		if msg != "" {
			warmFail++
		}
	}
	m.log(job.ID, fmt.Sprintf("预热完成：耗时 %s，ready %d/%d，失败 %d（失败链路默认不进 fire）", time.Since(warmStart).Truncate(time.Millisecond), len(fireSet), len(accounts), warmFail))

	fireWall := time.Duration(0)
	if len(fireSet) == 0 {
		m.log(job.ID, "没有预热成功链路，跳过开火，仅落库 warm_failed 结果")
	} else {
		var ready sync.WaitGroup
		ready.Add(len(fireSet))
		fire := make(chan struct{})
		var fireGroup sync.WaitGroup
		fireGroup.Add(len(fireSet))
		var t0Nano atomic.Int64

		for _, item := range fireSet {
			go func(item fireItem) {
				defer fireGroup.Done()
				shot := item.Shot
				ready.Done()
				select {
				case <-ctx.Done():
					outcomes[item.Index] = barrierOutcome{AccountID: shot.Account.ID, Email: shot.Account.Email, Status: "failed", Error: "cancelled", WarmErr: warmErrs[item.Index]}
					return
				case <-fire:
				}
				sendAt := time.Now()
				baseNano := t0Nano.Load()
				// Hot path: one POST, no retry, no membership wait, no Redis, no seat-limit cancel.
				err := shot.Client.RequestJoinOnce(ctx, config.WorkspaceID, shot.Account.Token, shot.DeviceID)
				doneAt := time.Now()
				out := barrierOutcome{AccountID: shot.Account.ID, Email: shot.Account.Email, Status: "requested", WarmErr: warmErrs[item.Index], FireMs: doneAt.Sub(sendAt).Milliseconds()}
				if baseNano > 0 {
					out.SendOffsetMs = sendAt.Sub(time.Unix(0, baseNano)).Milliseconds()
				}
				if err != nil {
					out.Status = "failed"
					out.Error = err.Error()
				}
				outcomes[item.Index] = out
			}(item)
		}

		ready.Wait()
		if ctx.Err() != nil {
			close(fire)
			fireGroup.Wait()
			m.finish(job, "cancelled", 130, "齐射任务在开火前取消")
			return
		}
		// Do not log/Redis here — that would skew the barrier. Arm t0 then release.
		t0Nano.Store(time.Now().UnixNano())
		close(fire)
		fireGroup.Wait()
		fireWall = time.Since(time.Unix(0, t0Nano.Load()))

		var offsetSum int64
		var offsetMax int64
		for _, item := range fireSet {
			out := outcomes[item.Index]
			if out.SendOffsetMs > offsetMax {
				offsetMax = out.SendOffsetMs
			}
			offsetSum += out.SendOffsetMs
		}
		offsetAvg := int64(0)
		if len(fireSet) > 0 {
			offsetAvg = offsetSum / int64(len(fireSet))
		}
		m.log(job.ID, fmt.Sprintf("齐射网络阶段结束：wall %s；send偏移 avg %dms max %dms（热路径未写 Redis）", fireWall.Truncate(time.Millisecond), offsetAvg, offsetMax))
	}
	succeeded, failed := 0, 0
	seatFull := 0
	for _, out := range outcomes {
		result := JoinResult{
			JobID:       job.ID,
			AccountID:   out.AccountID,
			Email:       out.Email,
			WorkspaceID: config.WorkspaceID,
			Status:      out.Status,
			Error:       out.Error,
			CreatedAt:   nowISO(),
		}
		if out.WarmErr != "" && out.Error != "" {
			result.Error = out.Error + " | warm: " + out.WarmErr
		} else if out.WarmErr != "" && out.Error == "" {
			result.Error = "warm: " + out.WarmErr
		}
		_ = m.store.AddJoinResult(context.Background(), result)
		if out.Status == "requested" {
			succeeded++
		} else {
			failed++
			if isSeatLimitError(errors.New(out.Error)) {
				seatFull++
			}
		}
	}

	totalWall := time.Since(wallStart)
	summary := fmt.Sprintf("齐射完成：成功 %d，失败 %d，席位满响应 %d；ready枪数 %d/%d；开火 wall %s；总 wall %s",
		succeeded, failed, seatFull, len(fireSet), len(accounts), fireWall.Truncate(time.Millisecond), totalWall.Truncate(time.Millisecond))
	if ctx.Err() != nil {
		m.finish(job, "cancelled", 130, summary+"（含取消）")
		return
	}
	if succeeded == 0 && failed > 0 {
		m.finish(job, "failed", 1, summary)
		return
	}
	m.finish(job, "succeeded", 0, summary)
}

func (m *JobManager) runJoinJob(ctx context.Context, job Job, accountIDs []int64, config JoinConfig) {
	parentCtx := ctx
	ctx, stopJob := context.WithCancel(parentCtx)
	defer stopJob()
	defer func() {
		m.mu.Lock()
		delete(m.active, job.ID)
		m.mu.Unlock()
	}()

	started := nowISO()
	job.StartedAt = &started
	job.Status = "running"
	job.StatusLabel = statusLabel(job.Status)
	_ = m.store.UpdateJob(context.Background(), job)
	m.log(job.ID, fmt.Sprintf("载入 %d 个 Redis 账号，目标空间 %s", len(accountIDs), config.WorkspaceID))
	if config.AssignmentOffset > 0 {
		m.log(job.ID, fmt.Sprintf("已应用身份/代理排布偏移 %d", config.AssignmentOffset))
	}

	accounts, err := m.store.AccountsByIDs(ctx, accountIDs)
	if err != nil {
		m.finish(job, "failed", -1, "读取加密 AT 失败: "+err.Error())
		return
	}
	loadedCount := len(accounts)
	accounts, skippedAccounts, err := m.store.FilterAccountsWithoutWorkspaceSuccess(ctx, accounts, config.WorkspaceID)
	if err != nil {
		m.finish(job, "failed", -1, "预热过滤历史结果失败: "+err.Error())
		return
	}
	if len(skippedAccounts) > 0 {
		m.log(job.ID, fmt.Sprintf("预热过滤：%d/%d 个账号在当前 Workspace 已申请成功，已跳过", len(skippedAccounts), loadedCount))
	}
	if len(accounts) == 0 {
		m.finish(job, "succeeded", 0, fmt.Sprintf("预热完成：%d 个账号均已在当前 Workspace 申请成功，无需重复提交", loadedCount))
		return
	}
	proxies, err := m.store.ProxiesByIDs(ctx, config.ProxyIDs)
	if err != nil {
		m.finish(job, "failed", -1, "读取加密代理失败: "+err.Error())
		return
	}

	type routedClient struct {
		proxyID int64
		client  WorkspaceClient
	}
	var clients []routedClient
	if len(proxies) == 0 {
		httpClient, err := NewHTTPClient("")
		if err != nil {
			m.finish(job, "failed", -1, err.Error())
			return
		}
		clients = append(clients, routedClient{client: WorkspaceClient{BaseURL: m.workspaceBaseURL, HTTP: httpClient}})
		m.log(job.ID, "代理池为空，使用直连")
	} else {
		country := normalizeProxyRegion(config.Country, "JP")
		for _, proxy := range proxies {
			seed, err := ParseProxySeedEntry(proxy)
			if err != nil {
				m.finish(job, "failed", -1, fmt.Sprintf("Redis Seed #%d 无效: %s", proxy.ID, err))
				return
			}
			session, err := BuildProxySession(seed, country, 10)
			if err != nil {
				m.finish(job, "failed", -1, fmt.Sprintf("Redis Seed #%d 无法派生 SID: %s", proxy.ID, err))
				return
			}
			httpClient, err := NewHTTPClient(session.URL)
			if err != nil {
				m.finish(job, "failed", -1, fmt.Sprintf("Redis Seed #%d 会话无效: %s", proxy.ID, err))
				return
			}
			clients = append(clients, routedClient{
				proxyID: proxy.ID,
				client:  WorkspaceClient{BaseURL: m.workspaceBaseURL, HTTP: httpClient},
			})
		}
		m.log(job.ID, fmt.Sprintf("载入 %d 个加密 Seed，批处理运行时派生 SID 后按账号顺序循环分配", len(clients)))
	}

	type preparedJoin struct {
		account  Account
		route    routedClient
		deviceID string
	}
	prepared := make([]preparedJoin, 0, len(accounts))
	for index, account := range accounts {
		prepared = append(prepared, preparedJoin{
			account:  account,
			route:    clients[index%len(clients)],
			deviceID: randomDeviceID(),
		})
	}

	queue := make(chan preparedJoin, len(prepared))
	for _, item := range prepared {
		queue <- item
	}
	close(queue)

	results := make(chan JoinResult)
	workers := config.Concurrency
	if workers > len(accounts) {
		workers = len(accounts)
	}

	var group sync.WaitGroup
	var ready sync.WaitGroup
	var fatalMu sync.Mutex
	fatalReason := ""
	setFatal := func(reason string) {
		fatalMu.Lock()
		defer fatalMu.Unlock()
		if fatalReason == "" {
			fatalReason = reason
			m.log(job.ID, "检测到空间付费席位已满，立即停止后续申请: "+reason)
			stopJob()
		}
	}
	getFatal := func() string {
		fatalMu.Lock()
		defer fatalMu.Unlock()
		return fatalReason
	}

	startGate := make(chan struct{})
	ready.Add(workers)
	for range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			ready.Done()
			select {
			case <-ctx.Done():
				return
			case <-startGate:
			}
			for item := range queue {
				select {
				case <-ctx.Done():
					return
				default:
				}

				account := item.account
				route := item.route
				result := JoinResult{
					JobID:       job.ID,
					AccountID:   account.ID,
					Email:       account.Email,
					WorkspaceID: config.WorkspaceID,
					Status:      "failed",
					CreatedAt:   nowISO(),
				}

				err := m.requestJoinWithRetry(ctx, job.ID, route.client, config, account, item.deviceID)
				if err == nil {
					if config.WaitMember {
						result.Status = "joined"
					} else {
						result.Status = "requested"
					}
				} else {
					result.Error = err.Error()
					if isSeatLimitError(err) {
						setFatal(result.Error)
					}
				}
				results <- result
			}
		}()
	}

	ready.Wait()
	m.log(job.ID, fmt.Sprintf("数据预热完成：%d 个账号、%d 条路由、%d 个并发工作器已就绪，失败重试 %d 次", len(prepared), len(clients), workers, config.RetryAttempts))
	close(startGate)
	go func() {
		group.Wait()
		close(results)
	}()

	succeeded, failed := 0, 0
	for result := range results {
		_ = m.store.AddJoinResult(context.Background(), result)
		if result.Status == "requested" || result.Status == "joined" || result.Status == "succeeded" {
			succeeded++
			m.log(job.ID, fmt.Sprintf("成功 · %s", result.Email))
		} else {
			failed++
			m.log(job.ID, fmt.Sprintf("失败 · %s · %s", result.Email, result.Error))
		}
	}

	if reason := getFatal(); reason != "" {
		m.finish(job, "failed", 2, fmt.Sprintf("检测到空间席位已满，已停止剩余账号；成功 %d，失败 %d；原因：%s", succeeded, failed, reason))
		return
	}
	if parentCtx.Err() != nil {
		m.finish(job, "cancelled", 130, fmt.Sprintf("任务已取消，成功 %d，失败 %d", succeeded, failed))
		return
	}
	if failed > 0 {
		m.finish(job, "failed", 1, fmt.Sprintf("空间申请完成：成功 %d，失败 %d", succeeded, failed))
		return
	}
	m.finish(job, "succeeded", 0, fmt.Sprintf("空间申请完成：成功 %d，失败 0", succeeded))
}

func (m *JobManager) requestJoinWithRetry(ctx context.Context, jobID string, client WorkspaceClient, config JoinConfig, account Account, deviceID string) error {
	attempts := config.RetryAttempts + 1
	if attempts < 1 {
		attempts = 1
	}

	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		err := client.RequestJoin(ctx, config.WorkspaceID, account.Token, deviceID)
		if err == nil && config.WaitMember {
			err = client.WaitForMembership(ctx, config.WorkspaceID, account.Token, deviceID, config.MemberTimeout)
		}
		if err == nil {
			if attempt > 1 {
				m.log(jobID, fmt.Sprintf("重试成功 · %s · 第 %d 次", account.Email, attempt))
			}
			return nil
		}

		lastErr = err
		if isSeatLimitError(err) || ctx.Err() != nil || attempt == attempts {
			return err
		}

		m.log(jobID, fmt.Sprintf("失败重试 · %s · 第 %d/%d 次 · %s", account.Email, attempt, config.RetryAttempts, shortError(err)))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return lastErr
}

func isSeatLimitError(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "maximum paid seats") ||
		(strings.Contains(text, "paid_seat_count") && strings.Contains(text, "seats_entitled")) ||
		(strings.Contains(text, "paid seats") && strings.Contains(text, "maximum"))
}

func shortError(err error) string {
	if err == nil {
		return ""
	}
	text := strings.TrimSpace(err.Error())
	runes := []rune(text)
	if len(runes) <= 180 {
		return text
	}
	return string(runes[:180]) + "..."
}

func (m *JobManager) log(jobID, line string) {
	timestamped := time.Now().Format("15:04:05") + "  " + line
	_ = m.store.AppendLog(context.Background(), jobID, timestamped)
}

func (m *JobManager) finish(job Job, status string, exitCode int, message string) {
	m.log(job.ID, message)
	finished := nowISO()
	job.Status = status
	job.StatusLabel = statusLabel(status)
	job.FinishedAt = &finished
	job.ExitCode = &exitCode
	_ = m.store.UpdateJob(context.Background(), job)
}

func (m *JobManager) Cancel(jobID string) bool {
	m.mu.Lock()
	cancel, ok := m.active[jobID]
	m.mu.Unlock()
	if ok {
		cancel()
	}
	return ok
}

func newJobID() string {
	return newTypedJobID("join")
}

func newTypedJobID(kind string) string {
	random := make([]byte, 3)
	_, _ = rand.Read(random)
	return time.Now().Format("20060102-150405") + "-" + kind + "-" + hex.EncodeToString(random)
}
