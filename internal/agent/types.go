package agent

// 網頁 ↔ 宿主訊息的資料形狀（docs/web-protocol.md 第三節）。欄位名稱照協定（camelCase）；
// 選用的欄位以 omitempty 省略（網頁把沒有欄位與 null 視為相同）。

import "encoding/json"

type Option struct {
	Value       string   `json:"value"`
	Label       string   `json:"label"`
	Description string   `json:"description,omitempty"`
	Resolved    *string  `json:"resolved,omitempty"`
	Efforts     []string `json:"efforts,omitempty"`
	Effort      *string  `json:"effort,omitempty"`
}

type Command struct {
	Name         string `json:"name"`
	Description  string `json:"description"`
	ArgumentHint string `json:"argumentHint"`
}

type Usage struct {
	FetchedAt *int64        `json:"fetchedAt"`
	Stale     bool          `json:"stale"`
	Source    string        `json:"source"`
	Error     *string       `json:"error"`
	Windows   []UsageWindow `json:"windows"`
	Credits   *string       `json:"credits"`
	Note      *string       `json:"note"`
	// Codex 的免費重置次數與最早到期（毫秒）；不知道為 null
	ResetCredits         *int   `json:"resetCredits"`
	ResetCreditExpiresAt *int64 `json:"resetCreditExpiresAt"`
}

type UsageWindow struct {
	Key      string       `json:"key"`
	Label    string       `json:"label"`
	Percent  float64      `json:"percent"`
	ResetsAt *int64       `json:"resetsAt"`
	Severity string       `json:"severity"`
	History  [][2]float64 `json:"history"`
}

type Sessions struct {
	Open       int `json:"open"`
	Running    int `json:"running"`
	Waiting    int `json:"waiting"`
	Background int `json:"background"`
	Programs   int `json:"programs"`
	Subagents  int `json:"subagents"`
}

type AccountView struct {
	ID                  string   `json:"id"`
	Provider            string   `json:"provider"`
	Label               string   `json:"label"`
	Color               string   `json:"color"`
	IsSystemDefault     bool     `json:"isSystemDefault"`
	ExistingFolder      bool     `json:"existingFolder"`
	ConfigDirectory     string   `json:"configDirectory"`
	Email               *string  `json:"email"`
	Plan                *string  `json:"plan"`
	Status              string   `json:"status"`
	StatusText          string   `json:"statusText"`
	SafeMode            bool     `json:"safeMode"`
	ShareCustomizations bool     `json:"shareCustomizations"`
	ResetCreditBusy     bool     `json:"resetCreditBusy"`
	LoginBusy           bool     `json:"loginBusy"`
	DeviceCodeLogin     bool     `json:"deviceCodeLogin"`
	LoginExpiresAt      *int64   `json:"loginExpiresAt"`
	Usage               *Usage   `json:"usage"`
	Sessions            Sessions `json:"sessions"`
	Programs            any      `json:"programs,omitempty"` // 有背景程式的對話（sessions.programs > 0 才帶；bgprograms.go）
	// 帳戶目錄（配對後才有；sync_catalog.go）：logicalId 與 otherSessions 沒連結時是 null
	LogicalID     json.RawMessage `json:"logicalId,omitempty"`
	RemoteOnly    *bool           `json:"remoteOnly,omitempty"`
	Devices       json.RawMessage `json:"devices,omitempty"`
	OtherSessions json.RawMessage `json:"otherSessions,omitempty"`
}

type ProviderView struct {
	Key                  string `json:"key"`
	Name                 string `json:"name"`
	IsolatedAccounts     bool   `json:"isolatedAccounts"`
	SafeMode             bool   `json:"safeMode"`
	SharedCustomizations bool   `json:"sharedCustomizations"`
	ExistingFolders      []any  `json:"existingFolders"`
}

type CliView struct {
	Installed bool    `json:"installed"`
	Version   *string `json:"version"`
	Path      *string `json:"path"`
	Latest    *string `json:"latest"`
	Busy      bool    `json:"busy"`
	Status    string  `json:"status"`
	Error     *string `json:"error"`
	// 以下照 web-protocol 的 CliView（climgr.go）
	Provider        string         `json:"provider,omitempty"`
	Checking        bool           `json:"checking"`
	LatestError     *string        `json:"latestError"`
	UpdateAvailable bool           `json:"updateAvailable"`
	InstallKind     *string        `json:"installKind"`
	AutoUpdate      bool           `json:"autoUpdate"`
	Progress        *string        `json:"progress"`
	LastCheckedAt   *int64         `json:"lastCheckedAt"`
	CheckedAt       *int64         `json:"checkedAt"`
	Changing        bool           `json:"changing"`
	InstallBroken   *string        `json:"installBroken"`
	LastChange      *CliChangeView `json:"lastChange"`
	RestartPolicy   string         `json:"restartPolicy,omitempty"`
	// 熱更新彙總（clihotupdate.go）：還在跑舊版的對話數、排定換版的對話數
	RunningOnOldVersion int `json:"runningOnOldVersion"`
	RestartPending      int `json:"restartPending"`
}

// CliChangeView：最近一次已穩定的換版
type CliChangeView struct {
	From   *string `json:"from"`
	To     string  `json:"to"`
	Origin string  `json:"origin"` // "app" | "external"
	At     int64   `json:"at"`
}

type ConversationSummary struct {
	ID               string `json:"id"`
	AccountID        string `json:"accountId"`
	Provider         string `json:"provider"`
	Title            string `json:"title"`
	Group            string `json:"group"`
	UpdatedAt        int64  `json:"updatedAt"`
	WorkingDirectory string `json:"workingDirectory"`
	CustomFolder     bool   `json:"customFolder"`
	Running          bool   `json:"running"`
	Waiting          bool   `json:"waiting"`
	Unread           bool   `json:"unread"`
	Background       bool   `json:"background"`
	ProgramCount     int    `json:"programCount"`
	Titling          bool   `json:"titling"`
}

type Header struct {
	ID                    string    `json:"id"`
	AccountID             string    `json:"accountId"`
	Provider              string    `json:"provider"`
	Title                 string    `json:"title"`
	Model                 string    `json:"model"`
	Effort                string    `json:"effort"`
	DefaultEffort         *string   `json:"defaultEffort"`
	Permission            string    `json:"permission"`
	PermissionModes       []Option  `json:"permissionModes"`
	Models                []Option  `json:"models"`
	Commands              []Command `json:"commands"`
	WorkingDirectory      string    `json:"workingDirectory"`
	CustomFolder          bool      `json:"customFolder"`
	RecentFolders         []string  `json:"recentFolders"`
	IsDraft               bool      `json:"isDraft"`
	Running               bool      `json:"running"`
	Steer                 bool      `json:"steer"`
	ExplicitSendModes     bool      `json:"explicitSendModes,omitempty"` // 主機接受明確排隊／引導，與連線或上傳方式無關。
	ParallelTasks         bool      `json:"parallelTasks,omitempty"`
	Status                *string   `json:"status"`
	Titling               bool      `json:"titling"`
	StartedAt             *int64    `json:"startedAt"`
	Background            any       `json:"background"`
	CanBackground         bool      `json:"canBackground,omitempty"`  // 前景有能移到背景的指令或子代理（bgtasks.go）
	SessionStarted        *bool     `json:"sessionStarted,omitempty"` // 只有 Codex 對話（codexctl.go）
	Codex                 any       `json:"codex,omitempty"`          // 只有 Codex 對話：目標、速度、規劃模式、技能
	Programs              any       `json:"programs"`
	LastTurn              *string   `json:"lastTurn"`
	TurnLive              bool      `json:"turnLive"`
	Context               any       `json:"context"`
	AccountMissing        bool      `json:"accountMissing"`
	AccountDelegate       bool      `json:"accountDelegation"`
	PendingAccount        any       `json:"pendingAccount"`
	SwitchStopsBackground bool      `json:"switchStopsBackground"`
	FullContextHandoff    bool      `json:"fullContextHandoff,omitempty"`
	Restart               any       `json:"restart"`
	ConversationSync      any       `json:"conversationSync,omitempty"`
	ClaudeTerms           any       `json:"claudeTerms"`
	LastPrompt            *Prompt   `json:"lastPrompt"`
	// 對話操作（convops.go）：Claude 的 /goal、主代理與輸出風格、安全機制換過的模型、等額度重置
	Goal         any `json:"goal,omitempty"`
	Agent        any `json:"agent,omitempty"`
	Agents       any `json:"agents,omitempty"`
	OutputStyle  any `json:"outputStyle,omitempty"`
	OutputStyles any `json:"outputStyles,omitempty"`
	ModelSwitch  any `json:"modelSwitch,omitempty"`
	QuotaWait    any `json:"quotaWait,omitempty"`
}

type Prompt struct {
	ID          string `json:"id"`
	Seq         int64  `json:"seq"`
	Time        int64  `json:"time"`
	Text        string `json:"text"`
	Attachments int    `json:"attachments"`
}

type DiffLine struct {
	T string `json:"t"`
	S string `json:"s"`
}

type DiffStats struct {
	Add int `json:"add"`
	Del int `json:"del"`
}

type QuestionOption struct {
	Label       string  `json:"label"`
	Description string  `json:"description"`
	Preview     *string `json:"preview"`
}

type Question struct {
	ID         string           `json:"id"`
	Header     string           `json:"header"`
	Text       string           `json:"text"`
	Multi      bool             `json:"multi"`
	AllowOther bool             `json:"allowOther"`
	Secret     bool             `json:"secret"`
	Options    []QuestionOption `json:"options"`
}

type PlanStep struct {
	Text   string `json:"text"`
	Status string `json:"status"`
}

type Attachment struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Kind      string  `json:"kind"`
	Size      string  `json:"size"`
	Path      string  `json:"path"`
	ThumbURL  *string `json:"thumbUrl"`
	URL       *string `json:"url"`
	VideoInfo *string `json:"videoInfo,omitempty"` // 影片：「0:35・6 張畫面」
	Wave      string  `json:"wave,omitempty"`      // 語音訊息的錄音波形（一格一個 0～9 的數字；只有桌面這台錄的才有）
}

// Item 是對話裡的一筆（docs/web-protocol.md 的 Item）。存檔也用同一個形狀（items.json）。
type Item struct {
	ID                 string              `json:"id"`
	Kind               string              `json:"kind"`
	Status             string              `json:"status"`
	Time               int64               `json:"time"`
	Seq                int64               `json:"seq"`
	HTML               string              `json:"html"`
	NoticeKind         string              `json:"noticeKind,omitempty"`
	ToolKind           string              `json:"toolKind,omitempty"`
	ToolName           string              `json:"toolName,omitempty"`
	Title              string              `json:"title,omitempty"`
	Detail             string              `json:"detail,omitempty"`
	Output             string              `json:"output,omitempty"`
	Diff               []DiffLine          `json:"diff,omitempty"`
	DiffStats          *DiffStats          `json:"diffStats,omitempty"`
	FilePath           string              `json:"filePath,omitempty"`
	Decision           string              `json:"decision,omitempty"`
	CanAllowForSession bool                `json:"canAllowForSession,omitempty"`
	AllowSessionLabel  string              `json:"allowSessionLabel,omitempty"`
	DetailHTML         string              `json:"detailHtml,omitempty"`
	Questions          []Question          `json:"questions,omitempty"`
	Answers            map[string][]string `json:"answers,omitempty"`
	AnswerAsMessage    bool                `json:"answerAsMessage,omitempty"` // 答案當作下一則訊息送出（Codex 非同步提問）
	Plan               []PlanStep          `json:"plan,omitempty"`
	Attachments        []Attachment        `json:"attachments,omitempty"`
	ParallelTask       *ParallelTaskView   `json:"parallelTask,omitempty"`

	// Claude：送出時給 CLI 的訊息 uuid（回溯、取消插入要用；convops.go）
	CliUuid string `json:"cliUuid,omitempty"`

	// 以下只在宿主（不送給網頁）
	atts      []*attachment // 送出時帶的附件（回溯、取消插入要放回輸入區；重啟後沒有，改由 Attachments 還原：attrestore.go）
	Text      string        `json:"text,omitempty"`
	ToolUseID string        `json:"toolUseId,omitempty"`
	RequestID string        `json:"requestId,omitempty"`
}

type QueuedMessage struct {
	ID              string  `json:"id"`
	Text            string  `json:"text"`
	EditText        *string `json:"editText,omitempty"`
	AttachmentCount int     `json:"attachmentCount"`
	// 排隊時一起取走的附件（輸入區那一份已經清空）；輪到這則時才送出（attachcmds.go）
	atts []*attachment
	// 畫面與佇列顯示的文字（語音訊息的「語音訊息（0:12）」）；空＝同 Text
	display string
}

// shown：畫面、佇列顯示的文字
func (q QueuedMessage) shown() string {
	if q.display != "" {
		return q.display
	}
	return q.Text
}

type Composer struct {
	Attachments []Attachment    `json:"attachments"`
	Busy        bool            `json:"busy"`
	BusyText    *string         `json:"busyText"`
	Queue       []QueuedMessage `json:"queue"`
	Steering    *string         `json:"steering"`
	Steered     any             `json:"steered,omitempty"` // 最近插進這一輪、還可以取消的那則（steer.go）
}
