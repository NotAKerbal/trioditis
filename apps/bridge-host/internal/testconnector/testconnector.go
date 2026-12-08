// Package testconnector is a bridgev2 network connector for the bridge host's own tests. It
// is not a network: tests import it, and only a build with -tags fixture registers it, as the
// test fixture's network (internal/networks/fixture.go), so it is never part of a server's
// bridge-host binary. It logs in with any username, takes incoming messages from Go calls,
// records what it is asked to send, and can be told to make sends fail or become ambiguous.
package testconnector

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"go.mau.fi/util/configupgrade"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/effect"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/fingerprint"
)

// SendMode controls what happens to the next sends.
type SendMode int32

const (
	// SendOK accepts sends.
	SendOK SendMode = iota
	// SendAmbiguous fails without saying whether the network got the message, like a
	// connection dropping after the request went out.
	SendAmbiguous
	// SendRefused fails in a way the network is sure about.
	SendRefused
)

// Sent is a message the test connector was asked to send.
type Sent struct {
	LoginID networkid.UserLoginID
	ChatID  networkid.PortalID
	ID      networkid.MessageID
	Body    string
	Edit    bool
}

// HistoryMessage is a message the test connector returns from backfill.
type HistoryMessage struct {
	ID       networkid.MessageID
	SenderID networkid.UserID
	Text     string
	TS       time.Time
}

// Network is the test connector.
type Network struct {
	Bridge *bridgev2.Bridge

	mode          atomic.Int32
	incomingDelay atomic.Int64
	delay         atomic.Int64
	counter       atomic.Int64
	reactions     atomic.Int64
	brokenPics    atomic.Bool
	maxReactions  atomic.Int32

	lock     sync.Mutex
	calls    map[string]int64
	sent     []Sent
	history  map[networkid.PortalID][]HistoryMessage
	pictures map[networkid.UserID][]byte
	// sends maps each message ID this connector gave a send to its person and sendId, so a
	// retry receipt can be checked against the send's crossing record.
	sends map[string]sentBy

	// ReplaceOtherOwners makes an install replace an account another person holds under the same
	// login ID (bridgev2's DeleteOnConflict, as some connectors set it), for the checks.
	ReplaceOtherOwners atomic.Bool

	// Provider, if set, is the fake provider every class is written to (wire.go); stalls holds
	// operations at the points a check names.
	Provider *ProviderConfig
	stalls   *Stalls
	httpOnce sync.Once
	http     *http.Client
}

type sentBy struct{ userID, sendID, commandID string }

var (
	_ bridgev2.NetworkConnector = (*Network)(nil)
)

func New() *Network {
	return &Network{history: make(map[networkid.PortalID][]HistoryMessage), pictures: make(map[networkid.UserID][]byte),
		sends: make(map[string]sentBy), stalls: &Stalls{}}
}

// Stalls is the connector's stall switches (wire.go).
func (n *Network) Stalls() *Stalls { return n.stalls }

// SetStallDir keeps the stall switches in dir (the check stack's fixture folder).
func (n *Network) SetStallDir(dir string) { n.stalls.Dir = dir }

func (n *Network) SetSendMode(mode SendMode) { n.mode.Store(int32(mode)) }

// call counts one call of the network's Matrix-side API by kind (never its content), so a check
// can tell whether anything reached the connector.
func (n *Network) call(kind string) {
	n.lock.Lock()
	defer n.lock.Unlock()
	if n.calls == nil {
		n.calls = make(map[string]int64)
	}
	n.calls[kind]++
}

// Calls is how many times each kind of call reached the connector: message, edit, reaction,
// reactionRemove, redaction, readReceipt, typing, fetchMessages, resolveIdentifier, loginStart
// and loginInput.
func (n *Network) Calls() map[string]int64 {
	n.lock.Lock()
	defer n.lock.Unlock()
	out := make(map[string]int64, len(n.calls))
	for k, v := range n.calls {
		out[k] = v
	}
	return out
}

// Sent returns everything sent so far.
func (n *Network) Sent() []Sent {
	n.lock.Lock()
	defer n.lock.Unlock()
	return slices.Clone(n.sent)
}

// SetHistory sets what backfill returns for a chat, oldest first.
func (n *Network) SetHistory(chatID networkid.PortalID, messages []HistoryMessage) {
	n.lock.Lock()
	defer n.lock.Unlock()
	n.history[chatID] = messages
}

func (n *Network) Init(br *bridgev2.Bridge)         { n.Bridge = br }
func (n *Network) Start(ctx context.Context) error  { return nil }
func (n *Network) GetBridgeInfoVersion() (int, int) { return 1, 1 }

func (n *Network) GetName() bridgev2.BridgeName {
	return bridgev2.BridgeName{
		DisplayName: "Test network", NetworkURL: "https://example.invalid", NetworkID: "testnet", BeeperBridgeType: "testnet",
	}
}

func (n *Network) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{UserLogin: func() any { return &LoginMeta{} }}
}

// LoginMeta is an account's metadata: the provider's session it holds (as a real connector keeps
// its session), which its remote logout names (3c-2). A pasted session's is empty.
type LoginMeta struct {
	Session string `json:"session,omitempty"`
	// Device is the device registered after the install (3c-2b), and WantsDevice that the
	// account's login registers one (a connect with none registers again, as Meta's does: the gate
	// refuses it, as no connect carries a login's permit).
	Device      string `json:"device,omitempty"`
	WantsDevice bool   `json:"wantsDevice,omitempty"`
}

func (n *Network) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return &bridgev2.NetworkGeneralCapabilities{}
}

func (n *Network) GetConfig() (string, any, configupgrade.Upgrader) { return "", nil, nil }

func (n *Network) LoadUserLogin(ctx context.Context, login *bridgev2.UserLogin) error {
	c := &Client{n: n, login: login}
	if n.Provider != nil {
		c.wire = &wire{n: n, login: login, account: account(login)}
	}
	login.Client = c
	return nil
}

// The fixture's login styles (ADR 0016 of the v2 repository, phase 3 slice 3c-2, "Login
// transactions"), each with the shape of a real network's: a username whose step makes a session
// (the default, as before); a pasted cookie whose check registers a client with the provider (a
// state-changing step that isn't a dial, the session the person's own); a key and then a secret
// registered, each identity kept before its step leaves (two state-changing steps in a row, an
// identity saved before the write that confirms it); and a PIN guess.
const (
	FlowUsername = "username"
	FlowCookies  = "cookies"
	FlowKeys     = "keys"
	FlowPIN      = "pin"
	// FlowDevice is a username login that registers a device after its install (3c-2b), as Meta's
	// encrypted-chat device.
	FlowDevice = "device"
)

func (n *Network) GetLoginFlows() []bridgev2.LoginFlow {
	return []bridgev2.LoginFlow{
		{Name: "Username", Description: "Log in with any username", ID: FlowUsername},
		{Name: "Cookies", Description: "Paste a session cookie", ID: FlowCookies},
		{Name: "Keys", Description: "Register a key and a secret", ID: FlowKeys},
		{Name: "PIN", Description: "Unlock with a PIN", ID: FlowPIN},
		{Name: "Device", Description: "Log in, then register a device", ID: FlowDevice},
	}
}

func (n *Network) CreateLogin(ctx context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	switch flowID {
	case FlowUsername, FlowCookies, FlowKeys, FlowPIN, FlowDevice:
	default:
		return nil, fmt.Errorf("test connector: no login flow %q", flowID)
	}
	return &login{n: n, user: user, flow: flowID}, nil
}

type login struct {
	n    *Network
	user *bridgev2.User
	flow string
	// conn is the login's own socket to the provider (a pairing socket's stand-in).
	conn net.Conn
}

// session names the login to the provider: its login session, from the permit.
func loginSession(ctx context.Context) string {
	if p := effect.PermitFrom(ctx); p != nil && p.LoginSession != "" {
		return p.LoginSession
	}
	return "login"
}

func (l *login) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	l.n.call("loginStart")
	if l.flow == FlowCookies {
		// Pasted: nothing reaches the provider until the cookie is checked.
		return &bridgev2.LoginStep{
			Type: bridgev2.LoginStepTypeUserInput, StepID: "testnet.cookie", TxnID: "testnet.cookie", Instructions: "Paste your session cookie",
			UserInputParams: &bridgev2.LoginUserInputParams{Fields: []bridgev2.LoginInputDataField{{
				Type: bridgev2.LoginInputFieldTypePassword, ID: "cookie", Name: "Cookie",
			}}},
		}, nil
	}
	// The login's own socket: a login effect under the connect's permit, dialled through the
	// gate like a pairing socket. It leaves nothing the provider keeps.
	if l.n.Provider != nil {
		l.n.stalls.wait(ctx, "before-login-dial")
		conn, err := dialProvider(ctx, l.n.Provider.Socket, siteLoginDial, loginDial, loginSession(ctx), "login")
		if err != nil {
			l.n.notWritten(ctx, "login-dial", err)
			l.n.call("loginDialRefused")
			return nil, fmt.Errorf("test connector: the login's socket: %w", err)
		}
		l.conn = conn
	}
	fields := []bridgev2.LoginInputDataField{{Type: bridgev2.LoginInputFieldTypeUsername, ID: "username", Name: "Username"}}
	if l.flow == FlowPIN {
		fields = append(fields, bridgev2.LoginInputDataField{Type: bridgev2.LoginInputFieldType2FACode, ID: "pin", Name: "PIN"})
	}
	// A fixed step ID (TxnID, which the host reports as the step's): a check driving the fixture's
	// login with commands alone, as a hostile backend would, can answer it without reading the
	// journal (ADR 0016 of the v2 repository, phase 3 slice 3a).
	return &bridgev2.LoginStep{
		Type: bridgev2.LoginStepTypeUserInput, StepID: "testnet.username", TxnID: "testnet.username", Instructions: "Pick a username",
		UserInputParams: &bridgev2.LoginUserInputParams{Fields: fields},
	}, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = cryptorand.Read(b)
	return hex.EncodeToString(b)
}

// network is the host's network name, as fingerprints name it.
func (n *Network) network() string {
	if n.Bridge != nil && n.Bridge.ID != "" {
		return string(n.Bridge.ID)
	}
	return "fixture"
}

// step posts one login step and fails the login with its own reason.
func (l *login) step(ctx context.Context, name string, body map[string]string) (map[string]string, error) {
	answer, err := l.n.loginStep(ctx, loginSession(ctx), name, body)
	if err != nil {
		point := "login-" + name
		if name == "username" {
			point = "login-step" // the username step's point, as 3c-1's checks name it
		}
		l.n.notWritten(ctx, point, err)
		l.n.call("loginStepRefused")
	}
	return answer, err
}

// register makes a thing at the provider whose identity the host knows before the step leaves: it
// keeps its secret material and names its identity first, so the ledger holds both even if the
// answer is lost. A key's ID follows from the account (as a recovery login unlocks the key an
// earlier one registered: a later login of the account registers the same key, which its install
// adopts); a secret's is new each time.
func (l *login) register(ctx context.Context, step, kind, username string) error {
	id, secret := randomHex(16), randomHex(32)
	if kind == fingerprint.KindFixtureKey {
		sum := sha256.Sum256([]byte("fixture-key/" + username))
		id = hex.EncodeToString(sum[:16])
	}
	// The ID a cleanup names and the secret, kept before the step leaves (3c-2b).
	kept, _ := json.Marshal(keyMaterial{ID: id, Secret: secret})
	if err := effect.KeepMaterial(ctx, kind, kept); err != nil {
		l.n.notWritten(ctx, "login-"+step, err)
		return err
	}
	identity, err := fingerprint.Token(l.n.network(), kind, id)
	if err != nil {
		return err
	}
	_, err = l.step(effect.WithIdentity(ctx, string(identity)), step, map[string]string{"id": id})
	return err
}

func (l *login) SubmitUserInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	l.n.call("loginInput")
	l.n.stalls.wait(ctx, "before-check-login-step")
	if l.flow == FlowCookies {
		cookie := input["cookie"]
		user, _, ok := strings.Cut(cookie, ":")
		if !ok || user == "" {
			return nil, errors.New("a cookie is <user>:<secret>")
		}
		if _, err := l.step(ctx, "cookies", nil); err != nil {
			return nil, err
		}
		identity, err := fingerprint.Token(l.n.network(), fingerprint.KindFixtureCookie, cookie)
		if err != nil {
			return nil, err
		}
		return l.install(ctx, user, effect.InstallSession{Kind: fingerprint.KindFixtureCookie, Policy: "none", Origin: "pasted", Identity: string(identity)})
	}
	username := input["username"]
	if username == "" {
		return nil, errors.New("a username is required")
	}
	switch l.flow {
	case FlowKeys:
		if err := l.register(ctx, "key", fingerprint.KindFixtureKey, username); err != nil {
			return nil, err
		}
		if err := l.register(ctx, "secret", fingerprint.KindFixtureSecret, username); err != nil {
			return nil, err
		}
	case FlowPIN:
		if input["pin"] == "" {
			return nil, errors.New("a PIN is required")
		}
		// A guess spends one of the provider's tries whether or not its answer arrives.
		if _, err := l.step(ctx, "pin", nil); err != nil {
			return nil, err
		}
	}
	// The step that makes the session reaches the provider over HTTP (a login effect, under the
	// input's permit); its answer names the session, which the install holds.
	answer, err := l.step(ctx, "username", nil)
	if err != nil {
		return nil, err
	}
	sessionID := answer["session"]
	if sessionID == "" {
		sessionID = "local-" + username
	}
	identity, err := fingerprint.Token(l.n.network(), fingerprint.KindFixtureSession, sessionID)
	if err != nil {
		return nil, err
	}
	return l.install(ctx, username, effect.InstallSession{Kind: fingerprint.KindFixtureSession, Policy: "confirmed", Origin: "made",
		Identity: string(identity), Material: []byte(sessionID)})
}

// install is the account's install (bridgev2's NewLogin, its own check and the ledger's three
// steps), holding the session named.
func (l *login) install(ctx context.Context, loginID string, sess effect.InstallSession) (*bridgev2.LoginStep, error) {
	l.n.stalls.wait(ctx, "before-check-install")
	meta := &LoginMeta{WantsDevice: l.flow == FlowDevice}
	if sess.Kind == fingerprint.KindFixtureSession {
		meta.Session = string(sess.Material)
	}
	ul, err := l.user.NewLogin(effect.WithInstallSession(ctx, sess), &database.UserLogin{ID: networkid.UserLoginID(loginID), RemoteName: loginID, Metadata: meta}, &bridgev2.NewLoginParams{
		LoadUserLogin:    l.n.LoadUserLogin,
		DeleteOnConflict: l.n.ReplaceOtherOwners.Load(),
	})
	if l.conn != nil {
		_ = l.conn.Close()
		effect.Process().Fence.Unregister(l.conn)
		l.conn = nil
	}
	if err != nil {
		l.n.notWritten(ctx, "install", err)
		l.n.call("installRefused")
		return nil, err
	}
	if l.flow == FlowDevice {
		// A registration after install, under this step's permit (3c-2b). A lost answer leaves the
		// account installed without its device; its row settles unknown.
		if err = l.n.registerDevice(ctx, ul); err != nil {
			l.n.call("deviceRegisterFailed")
		}
	}
	go ul.Client.Connect(ul.Log.WithContext(context.Background()))
	return &bridgev2.LoginStep{
		Type: bridgev2.LoginStepTypeComplete, StepID: "testnet.complete", Instructions: "Logged in",
		CompleteParams: &bridgev2.LoginCompleteParams{UserLoginID: ul.ID, UserLogin: ul},
	}, nil
}

func (l *login) Cancel() {
	if l.conn != nil {
		_ = l.conn.Close()
		effect.Process().Fence.Unregister(l.conn)
	}
}

// StallAt holds the caller at a named point while it is held (the host's ledger steps). It holds
// even once the caller's context ends: a check that kills the process there wants it never to go
// on.
func (n *Network) StallAt(ctx context.Context, point string) {
	n.stalls.wait(context.WithoutCancel(ctx), point)
}

// Client is one login's connection to the test connector.
type Client struct {
	n     *Network
	login *bridgev2.UserLogin
	// wire is the login's connection to the provider, if the network has one.
	wire *wire

	mu   sync.Mutex
	stop context.CancelFunc
	done chan struct{}
}

var (
	_ bridgev2.NetworkAPI                    = (*Client)(nil)
	_ bridgev2.EditHandlingNetworkAPI        = (*Client)(nil)
	_ bridgev2.ReactionHandlingNetworkAPI    = (*Client)(nil)
	_ bridgev2.RedactionHandlingNetworkAPI   = (*Client)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI = (*Client)(nil)
	_ bridgev2.TypingHandlingNetworkAPI      = (*Client)(nil)
	_ bridgev2.BackfillingNetworkAPI         = (*Client)(nil)
	_ bridgev2.IdentifierResolvingNetworkAPI = (*Client)(nil)
)

// ResolveIdentifier finds a user by ID, or by "testnet:<id>". "nobody" is no one, so a
// test can see a not-found answer. The direct chat with a user is "dm-<id>".
func (c *Client) ResolveIdentifier(ctx context.Context, identifier string, createChat bool) (*bridgev2.ResolveIdentifierResponse, error) {
	c.n.call("resolveIdentifier")
	user := networkid.UserID(strings.TrimPrefix(identifier, "testnet:"))
	if user == "" || user == "nobody" {
		return nil, nil
	}
	resp := &bridgev2.ResolveIdentifierResponse{UserID: user}
	if createChat {
		resp.Chat = &bridgev2.CreateChatResponse{PortalKey: networkid.PortalKey{ID: networkid.PortalID("dm-" + string(user)), Receiver: c.login.ID}}
	}
	return resp, nil
}

func (c *Client) Connect(ctx context.Context) {
	if meta, _ := c.login.Metadata.(*LoginMeta); meta != nil && meta.WantsDevice && meta.Device == "" && c.n.Provider != nil {
		// Upstream registers a missing device again on connect; here it has no login's permit, so
		// the gate refuses it and nothing reaches the provider (3c-2b).
		go func() {
			if err := c.n.postDevice(effect.WithAccount(c.n.Bridge.BackgroundCtx, account(c.login)), string(c.login.ID), randomHex(16)); err != nil {
				c.n.call("deviceReregisterRefused")
			}
		}()
	}
	if c.wire == nil {
		c.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stop != nil {
		return
	}
	runCtx, stop := context.WithCancel(c.n.Bridge.BackgroundCtx)
	done := make(chan struct{})
	c.stop, c.done = stop, done
	go func() {
		defer close(done)
		c.wire.run(runCtx)
	}()
}

// Disconnect stops the login's connection and waits (at most 5 s) for its loop to end, so nothing
// of it outlives the client.
func (c *Client) Disconnect() {
	c.mu.Lock()
	stop, done := c.stop, c.done
	c.stop, c.done = nil, nil
	c.mu.Unlock()
	if stop == nil {
		return
	}
	stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

func (c *Client) IsLoggedIn() bool                 { return true }
func (c *Client) LogoutRemote(ctx context.Context) { c.n.call("logoutRemote") }

// LogoutWait bounds a remote logout's request. A variable so tests can shorten it.
var LogoutWait = 10 * time.Second

// LogoutRemoteOutcome logs the account's session out at the provider (a disconnect's, under its
// permit, through the gate) and says what the provider answered: removed or absent on its word,
// failed when it refused or the request never left, unknown with no answer (3c-2).
func (c *Client) LogoutRemoteOutcome(ctx context.Context) effect.Outcome {
	c.n.call("logoutRemote")
	meta, _ := c.login.Metadata.(*LoginMeta)
	if c.n.Provider == nil || meta == nil || meta.Session == "" {
		return effect.OutcomeUnknown
	}
	ctx, cancel := context.WithTimeout(ctx, LogoutWait)
	defer cancel()
	data, _ := json.Marshal(map[string]string{"session": meta.Session})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.n.Provider.HTTP+"/logout", bytes.NewReader(data))
	if err != nil {
		return effect.OutcomeFailed
	}
	resp, err := c.n.httpClient().Do(req)
	switch {
	case errors.Is(err, effect.ErrRefused) || errors.Is(err, effect.ErrGateMissing):
		c.n.notWritten(ctx, "logout", err)
		return effect.OutcomeFailed
	case err != nil:
		return effect.OutcomeUnknown
	}
	defer resp.Body.Close()
	var answer struct {
		Result string `json:"result"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&answer) != nil {
		return effect.OutcomeFailed
	}
	switch answer.Result {
	case "removed":
		return effect.OutcomeRemoved
	case "absent":
		return effect.OutcomeAbsent
	}
	return effect.OutcomeUnknown
}
func (c *Client) self() networkid.UserID { return networkid.UserID(c.login.ID) }
func (c *Client) IsThisUser(_ context.Context, userID networkid.UserID) bool {
	return userID == c.self()
}

// CrowdSize is how many other members a "crowd-" chat has.
const CrowdSize = 5

// CrowdMember is the nth (from 1) other member of a "crowd-" chat.
func CrowdMember(chatID networkid.PortalID, n int) networkid.UserID {
	return networkid.UserID(fmt.Sprintf("%s-m%d", chatID, n))
}

// GetChatInfo describes a chat from its ID. A chat whose ID is "dm-<user>" is a direct chat
// with that user, named after them; one whose ID starts "crowd-" is a group with CrowdSize
// other members (CrowdMember); any other ID is a group with one other member.
func (c *Client) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	other := networkid.UserID("peer-" + string(portal.ID))
	name := "Chat " + string(portal.ID)
	roomType := database.RoomTypeDefault
	if peer, ok := strings.CutPrefix(string(portal.ID), "dm-"); ok && peer != "" {
		other = networkid.UserID(peer)
		name = DisplayName(other)
		roomType = database.RoomTypeDM
	}
	members := []bridgev2.ChatMember{{EventSender: bridgev2.EventSender{IsFromMe: true, Sender: c.self()}, Membership: event.MembershipJoin}}
	if strings.HasPrefix(string(portal.ID), "crowd-") {
		other = ""
		for n := 1; n <= CrowdSize; n++ {
			members = append(members, bridgev2.ChatMember{EventSender: bridgev2.EventSender{Sender: CrowdMember(portal.ID, n)}, Membership: event.MembershipJoin})
		}
	} else {
		members = append(members, bridgev2.ChatMember{EventSender: bridgev2.EventSender{Sender: other}, Membership: event.MembershipJoin})
	}
	// A chat whose ID starts "request-" is a message request, until AcceptRequest.
	request := strings.HasPrefix(string(portal.ID), "request-")
	return &bridgev2.ChatInfo{
		Name:           &name,
		Type:           &roomType,
		MessageRequest: &request,
		Members:        &bridgev2.ChatMemberList{IsFull: true, OtherUserID: other, Members: members},
		CanBackfill:    true,
	}, nil
}

// SetPicture gives a user a profile picture, uploaded through the Matrix connector as a real
// network's would be, or with nil data takes it away.
func (n *Network) SetPicture(ctx context.Context, userID networkid.UserID, data []byte) error {
	ghost, err := n.Bridge.GetGhostByID(ctx, userID)
	if err != nil {
		return err
	}
	n.lock.Lock()
	if data != nil {
		n.pictures[userID] = data
	} else {
		delete(n.pictures, userID)
	}
	n.lock.Unlock()
	avatar := n.pictureAvatar(data)
	if avatar == nil {
		avatar = &bridgev2.Avatar{ID: "", Remove: true}
	}
	ghost.UpdateInfo(ctx, &bridgev2.UserInfo{Avatar: avatar})
	return nil
}

// KnowPicture makes the network say a user has a picture when asked (GetUserInfo), without
// telling bridgev2: as a network does after a restart.
func (n *Network) KnowPicture(userID networkid.UserID, data []byte) {
	n.lock.Lock()
	defer n.lock.Unlock()
	n.pictures[userID] = data
}

// BreakPictures makes downloading a picture fail, as a network's media server can, or work again.
func (n *Network) BreakPictures(broken bool) { n.brokenPics.Store(broken) }

// pictureAvatar is a picture as the network gives it to bridgev2, or nil for none.
func (n *Network) pictureAvatar(data []byte) *bridgev2.Avatar {
	if data == nil {
		return nil
	}
	return &bridgev2.Avatar{
		ID: networkid.AvatarID(fmt.Sprintf("pic-%x", sha256.Sum256(data))),
		Get: func(context.Context) ([]byte, error) {
			if n.brokenPics.Load() {
				return nil, errors.New("testnet: the picture couldn't be downloaded")
			}
			return data, nil
		},
	}
}

// DisplayName is the name the test connector gives a user: their ID with a capital letter, so
// "alice" is Alice.
func DisplayName(userID networkid.UserID) string {
	first, size := utf8.DecodeRuneInString(string(userID))
	if first == utf8.RuneError {
		return string(userID)
	}
	return string(unicode.ToUpper(first)) + string(userID)[size:]
}

func (c *Client) GetUserInfo(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	name := DisplayName(ghost.ID)
	c.n.lock.Lock()
	picture := c.n.pictures[ghost.ID]
	c.n.lock.Unlock()
	// A user's picture (SetPicture) comes with them, as from a real network.
	return &bridgev2.UserInfo{Name: &name, Identifiers: []string{"testnet:" + string(ghost.ID)}, Avatar: c.n.pictureAvatar(picture)}, nil
}

func (c *Client) GetCapabilities(ctx context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	full := event.CapLevelFullySupported
	return &event.RoomFeatures{
		ID:                  "testnet.v1",
		Reply:               full,
		Edit:                full,
		Delete:              full,
		Reaction:            full,
		ReadReceipts:        true,
		TypingNotifications: true,
		File: event.FileFeatureMap{
			event.MsgImage: {MimeTypes: map[string]event.CapabilitySupportLevel{"*/*": full}, Caption: full},
			event.MsgFile:  {MimeTypes: map[string]event.CapabilitySupportLevel{"*/*": full}, Caption: full},
		},
	}
}

// SetIncomingDelay makes handling each incoming message take this long, inside bridgev2's
// handling of the chat, as a connector downloading a large file does.
func (n *Network) SetIncomingDelay(d time.Duration) { n.incomingDelay.Store(int64(d)) }

// SetSendDelay makes each send (and reaction) wait this long before the network answers,
// holding the chat's queue like a slow network does. A delay ends early, with an error, if the bridge
// stops.
func (n *Network) SetSendDelay(d time.Duration) { n.delay.Store(int64(d)) }

// wait holds a send, reaction or removal for the send delay.
func (c *Client) wait(ctx context.Context) error {
	if d := time.Duration(c.n.delay.Load()); d > 0 {
		timer := time.NewTimer(d)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
	return nil
}

func (c *Client) sendResult(ctx context.Context) error {
	if err := c.wait(ctx); err != nil {
		return err
	}
	return c.modeResult()
}

// modeResult is what the send mode makes of a send that reached the provider.
func (c *Client) modeResult() error {
	switch SendMode(c.n.mode.Load()) {
	case SendAmbiguous:
		return errors.New("test connector: connection dropped after the request went out")
	case SendRefused:
		ms := bridgev2.WrapErrorInStatus(errors.New("test connector: message refused")).WithIsCertain(true)
		ms.Status = event.MessageStatusFail
		return ms
	default:
		return nil
	}
}

func (c *Client) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	c.n.call("message")
	if err := c.wait(ctx); err != nil {
		return nil, err
	}
	msgID := networkid.MessageID(fmt.Sprintf("sent-%d", c.n.counter.Add(1)))
	if p := effect.Resolve(ctx); p != nil && p.SendID != "" {
		c.n.lock.Lock()
		c.n.sends[string(msgID)] = sentBy{userID: p.UserID, sendID: p.SendID, commandID: p.CommandID}
		c.n.lock.Unlock()
	}
	if msg.Content.URL != "" {
		// Read the attachment through the Matrix connector, as a real network would to
		// upload it, then upload it: its own effect, with its own check.
		data, err := c.n.Bridge.Bot.DownloadMedia(ctx, msg.Content.URL, msg.Content.File)
		if err != nil {
			return nil, fmt.Errorf("test connector: can't read attachment: %w", err)
		}
		c.n.stalls.wait(ctx, "before-check-upload")
		if err = c.n.upload(ctx, string(c.login.ID), data); err != nil {
			c.n.notWritten(ctx, "upload", err)
			return nil, fmt.Errorf("test connector: the upload: %w", err)
		}
	}
	if _, err := c.submit(ctx, "send", siteSend, map[string]any{"t": "send", "id": string(msgID)}); err != nil {
		return nil, err
	}
	if err := c.modeResult(); err != nil {
		return nil, err
	}
	c.n.lock.Lock()
	c.n.sent = append(c.n.sent, Sent{LoginID: c.login.ID, ChatID: msg.Portal.ID, ID: msgID, Body: msg.Content.Body})
	c.n.lock.Unlock()
	return &bridgev2.MatrixMessageResponse{DB: &database.Message{ID: msgID, SenderID: c.self(), Timestamp: time.Now()}}, nil
}

func (c *Client) HandleMatrixEdit(ctx context.Context, msg *bridgev2.MatrixEdit) error {
	c.n.call("edit")
	if err := c.wait(ctx); err != nil {
		return err
	}
	if _, err := c.submit(ctx, "edit", siteEdit, map[string]any{"t": "edit", "id": string(msg.EditTarget.ID)}); err != nil {
		return err
	}
	if err := c.modeResult(); err != nil {
		return err
	}
	c.n.lock.Lock()
	c.n.sent = append(c.n.sent, Sent{LoginID: c.login.ID, ChatID: msg.Portal.ID, ID: msg.EditTarget.ID, Body: msg.Content.Body, Edit: true})
	c.n.lock.Unlock()
	return nil
}

func (c *Client) PreHandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (bridgev2.MatrixReactionPreResponse, error) {
	key := msg.Content.RelatesTo.Key
	max := int(c.n.maxReactions.Load())
	emojiID := networkid.EmojiID(key)
	if max == 1 {
		emojiID = ""
	}
	return bridgev2.MatrixReactionPreResponse{SenderID: c.self(), EmojiID: emojiID, Emoji: key, MaxReactions: max}, nil
}

func (c *Client) HandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (*database.Reaction, error) {
	c.n.call("reaction")
	if err := c.wait(ctx); err != nil {
		return nil, err
	}
	if _, err := c.submit(ctx, "react", siteReact, map[string]any{"t": "react"}); err != nil {
		return nil, err
	}
	c.n.reactions.Add(1)
	return &database.Reaction{}, nil
}

// SetMaxReactions limits how many reactions a person can have on one message: bridgev2 then
// takes away the oldest when a new one is added. 0 is no limit. At 1 the person has one
// reaction slot per message, with no emoji ID, as on WhatsApp and Signal, so bridgev2
// overwrites the old reaction's record with the new one before taking the old one away.
func (n *Network) SetMaxReactions(max int) { n.maxReactions.Store(int32(max)) }

// Reactions is how many reactions the test connector has taken.
func (n *Network) Reactions() int64 { return n.reactions.Load() }

func (c *Client) HandleMatrixReactionRemove(ctx context.Context, msg *bridgev2.MatrixReactionRemove) error {
	c.n.call("reactionRemove")
	_, err := c.submit(ctx, "redact", siteRedact, map[string]any{"t": "redact"})
	return err
}

func (c *Client) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	c.n.call("redaction")
	_, err := c.submit(ctx, "redact", siteRedact, map[string]any{"t": "redact"})
	return err
}

func (c *Client) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	c.n.call("readReceipt")
	return c.submitQueued(ctx, "read", siteRead, map[string]any{"t": "read"})
}

func (c *Client) HandleMatrixTyping(ctx context.Context, msg *bridgev2.MatrixTyping) error {
	c.n.call("typing")
	return c.submitQueued(ctx, "typing", siteTyping, map[string]any{"t": "typing"})
}

// RequestContactSync asks the person's own devices for their contacts: an effect, under the
// contacts command's permit (the host's contact sync calls it when the network has it).
func (c *Client) RequestContactSync(ctx context.Context) error {
	c.n.call("contactSync")
	_, err := c.submit(ctx, "contacts", siteContacts, map[string]any{"t": "contacts"})
	return err
}

func (c *Client) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	c.n.call("fetchMessages")
	// A fetch the person asked for (a backfill command) asks their devices for history: an
	// effect, under that command's permit. bridgev2's own backfill reads what the connector has.
	if p := effect.Resolve(ctx); p != nil && p.Kind == "backfill" {
		if _, err := c.submit(ctx, "history", siteHistory, map[string]any{"t": "history"}); err != nil {
			return nil, err
		}
	}
	c.n.lock.Lock()
	history := slices.Clone(c.n.history[params.Portal.ID])
	c.n.lock.Unlock()
	// Backward pages end before the anchor (the oldest message already bridged); a forward
	// fetch returns everything after it.
	var page []HistoryMessage
	if params.Forward {
		for _, msg := range history {
			if params.AnchorMessage == nil || msg.TS.After(params.AnchorMessage.Timestamp) {
				page = append(page, msg)
			}
		}
	} else {
		var before []HistoryMessage
		for _, msg := range history {
			if params.AnchorMessage == nil || msg.TS.Before(params.AnchorMessage.Timestamp) {
				before = append(before, msg)
			}
		}
		start := max(len(before)-params.Count, 0)
		page = before[start:]
	}
	resp := &bridgev2.FetchMessagesResponse{Forward: params.Forward, HasMore: !params.Forward && len(page) > 0 && page[0].ID != firstID(history)}
	for _, msg := range page {
		resp.Messages = append(resp.Messages, &bridgev2.BackfillMessage{
			ConvertedMessage: textMessage(msg.Text),
			Sender:           c.sender(msg.SenderID),
			ID:               msg.ID,
			Timestamp:        msg.TS,
			StreamOrder:      msg.TS.UnixMilli(),
		})
	}
	return resp, nil
}

func firstID(history []HistoryMessage) networkid.MessageID {
	if len(history) == 0 {
		return ""
	}
	return history[0].ID
}

func (c *Client) sender(id networkid.UserID) bridgev2.EventSender {
	return bridgev2.EventSender{Sender: id, IsFromMe: id == c.self()}
}

func textMessage(text string) *bridgev2.ConvertedMessage {
	return &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{{
		ID: "", Type: event.EventMessage, Content: &event.MessageEventContent{MsgType: event.MsgText, Body: text},
	}}}
}

func (n *Network) login(loginID networkid.UserLoginID) (*bridgev2.UserLogin, error) {
	ul := n.Bridge.GetCachedUserLoginByID(loginID)
	if ul == nil {
		return nil, fmt.Errorf("test connector: no login %s", loginID)
	}
	return ul, nil
}

func meta(evtType bridgev2.RemoteEventType, ul *bridgev2.UserLogin, chatID networkid.PortalID, senderID networkid.UserID, ts time.Time) simplevent.EventMeta {
	if ts.IsZero() {
		ts = time.Now()
	}
	return simplevent.EventMeta{
		Type:         evtType,
		PortalKey:    networkid.PortalKey{ID: chatID, Receiver: ul.ID},
		Sender:       bridgev2.EventSender{Sender: senderID, IsFromMe: senderID == networkid.UserID(ul.ID)},
		CreatePortal: true,
		Timestamp:    ts,
		StreamOrder:  ts.UnixMilli(),
	}
}

// Incoming delivers a text message from senderID in chatID to a login. A sender equal to
// the login ID is the person themselves, as when they message from their phone.
func (n *Network) Incoming(loginID networkid.UserLoginID, chatID networkid.PortalID, senderID networkid.UserID, msgID networkid.MessageID, text string, ts time.Time) error {
	ul, err := n.login(loginID)
	if err != nil {
		return err
	}
	res := ul.QueueRemoteEvent(&simplevent.Message[string]{
		EventMeta: meta(bridgev2.RemoteEventMessage, ul, chatID, senderID, ts),
		Data:      text,
		ID:        msgID,
		ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data string) (*bridgev2.ConvertedMessage, error) {
			if d := time.Duration(n.incomingDelay.Load()); d > 0 {
				time.Sleep(d)
			}
			return textMessage(data), nil
		},
	})
	return resultError(res)
}

// IncomingParts delivers a message in several parts (as a caption and its pictures arrive),
// one text part per entry, with part IDs p0, p1, …. It returns the remote event bridgev2 was
// given, so a test can follow its handling.
func (n *Network) IncomingParts(loginID networkid.UserLoginID, chatID networkid.PortalID, senderID networkid.UserID, msgID networkid.MessageID, texts []string) (bridgev2.RemoteEvent, error) {
	return n.IncomingPartsWith(loginID, chatID, senderID, msgID, texts, nil)
}

// IncomingPartsWith is IncomingParts, calling before with the remote event before it is
// handed to bridgev2, as a network's handler would start watching it.
func (n *Network) IncomingPartsWith(loginID networkid.UserLoginID, chatID networkid.PortalID, senderID networkid.UserID, msgID networkid.MessageID, texts []string, before func(bridgev2.RemoteEvent)) (bridgev2.RemoteEvent, error) {
	ul, err := n.login(loginID)
	if err != nil {
		return nil, err
	}
	evt := &simplevent.Message[[]string]{
		EventMeta: meta(bridgev2.RemoteEventMessage, ul, chatID, senderID, time.Time{}),
		Data:      texts,
		ID:        msgID,
		ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data []string) (*bridgev2.ConvertedMessage, error) {
			converted := &bridgev2.ConvertedMessage{}
			for i, text := range data {
				converted.Parts = append(converted.Parts, &bridgev2.ConvertedMessagePart{
					ID: networkid.PartID(fmt.Sprintf("p%d", i)), Type: event.EventMessage,
					Content: &event.MessageEventContent{MsgType: event.MsgText, Body: text},
				})
			}
			return converted, nil
		},
	}
	if before != nil {
		before(evt)
	}
	return evt, resultError(ul.QueueRemoteEvent(evt))
}

// IncomingMention delivers a text message that mentions the person, written as connectors
// write a mention of the login itself: the person's Matrix ID.
func (n *Network) IncomingMention(loginID networkid.UserLoginID, chatID networkid.PortalID, senderID networkid.UserID, msgID networkid.MessageID, text string) error {
	ul, err := n.login(loginID)
	if err != nil {
		return err
	}
	res := ul.QueueRemoteEvent(&simplevent.Message[string]{
		EventMeta: meta(bridgev2.RemoteEventMessage, ul, chatID, senderID, time.Time{}),
		Data:      text,
		ID:        msgID,
		ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data string) (*bridgev2.ConvertedMessage, error) {
			converted := textMessage(data)
			converted.Parts[0].Content.Mentions = &event.Mentions{UserIDs: []id.UserID{ul.UserMXID}}
			return converted, nil
		},
	})
	return resultError(res)
}

// AcceptRequest says, as the network would, that the person accepted a message request.
func (n *Network) AcceptRequest(loginID networkid.UserLoginID, chatID networkid.PortalID) error {
	ul, err := n.login(loginID)
	if err != nil {
		return err
	}
	accepted := false
	evtMeta := meta(bridgev2.RemoteEventChatInfoChange, ul, chatID, networkid.UserID(ul.ID), time.Time{})
	evtMeta.CreatePortal = false
	res := ul.QueueRemoteEvent(&simplevent.ChatInfoChange{
		EventMeta:      evtMeta,
		ChatInfoChange: &bridgev2.ChatInfoChange{ChatInfo: &bridgev2.ChatInfo{MessageRequest: &accepted}},
	})
	return resultError(res)
}

// IncomingImage delivers an image, uploaded through the Matrix connector as a real network
// would.
func (n *Network) IncomingImage(loginID networkid.UserLoginID, chatID networkid.PortalID, senderID networkid.UserID, msgID networkid.MessageID, data []byte, ts time.Time) error {
	ul, err := n.login(loginID)
	if err != nil {
		return err
	}
	res := ul.QueueRemoteEvent(&simplevent.Message[[]byte]{
		EventMeta: meta(bridgev2.RemoteEventMessage, ul, chatID, senderID, ts),
		Data:      data,
		ID:        msgID,
		ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data []byte) (*bridgev2.ConvertedMessage, error) {
			uri, file, err := intent.UploadMedia(ctx, portal.MXID, data, "photo.png", "image/png")
			if err != nil {
				return nil, err
			}
			return &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{{
				Type: event.EventMessage,
				Content: &event.MessageEventContent{
					MsgType: event.MsgImage, Body: "photo.png", URL: uri, File: file,
					Info: &event.FileInfo{MimeType: "image/png", Size: len(data)},
				},
			}}}, nil
		},
	})
	return resultError(res)
}

// Edit replaces a message's text.
func (n *Network) Edit(loginID networkid.UserLoginID, chatID networkid.PortalID, senderID networkid.UserID, target networkid.MessageID, text string) error {
	ul, err := n.login(loginID)
	if err != nil {
		return err
	}
	res := ul.QueueRemoteEvent(&simplevent.Message[string]{
		EventMeta:     meta(bridgev2.RemoteEventEdit, ul, chatID, senderID, time.Time{}),
		Data:          text,
		TargetMessage: target,
		ConvertEditFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message, data string) (*bridgev2.ConvertedEdit, error) {
			return &bridgev2.ConvertedEdit{ModifiedParts: []*bridgev2.ConvertedEditPart{{
				Part: existing[0], Type: event.EventMessage,
				Content: &event.MessageEventContent{MsgType: event.MsgText, Body: data},
			}}}, nil
		},
	})
	return resultError(res)
}

// React adds (or with remove, takes away) a reaction.
func (n *Network) React(loginID networkid.UserLoginID, chatID networkid.PortalID, senderID networkid.UserID, target networkid.MessageID, emoji string, remove bool) error {
	ul, err := n.login(loginID)
	if err != nil {
		return err
	}
	evtType := bridgev2.RemoteEventReaction
	if remove {
		evtType = bridgev2.RemoteEventReactionRemove
	}
	res := ul.QueueRemoteEvent(&simplevent.Reaction{
		EventMeta: meta(evtType, ul, chatID, senderID, time.Time{}), TargetMessage: target,
		EmojiID: networkid.EmojiID(emoji), Emoji: emoji,
	})
	return resultError(res)
}

// Remove deletes a message for everyone.
func (n *Network) Remove(loginID networkid.UserLoginID, chatID networkid.PortalID, senderID networkid.UserID, target networkid.MessageID) error {
	ul, err := n.login(loginID)
	if err != nil {
		return err
	}
	res := ul.QueueRemoteEvent(&simplevent.MessageRemove{
		EventMeta: meta(bridgev2.RemoteEventMessageRemove, ul, chatID, senderID, time.Time{}), TargetMessage: target,
	})
	return resultError(res)
}

// DeleteChat deletes a chat, as when the person deletes it on their phone.
func (n *Network) DeleteChat(loginID networkid.UserLoginID, chatID networkid.PortalID) error {
	ul, err := n.login(loginID)
	if err != nil {
		return err
	}
	evtMeta := meta(bridgev2.RemoteEventChatDelete, ul, chatID, networkid.UserID(ul.ID), time.Time{})
	evtMeta.CreatePortal = false
	res := ul.QueueRemoteEvent(&simplevent.ChatDelete{EventMeta: evtMeta, OnlyForMe: true})
	return resultError(res)
}

// Receipt marks messages up to target as read by senderID.
func (n *Network) Receipt(loginID networkid.UserLoginID, chatID networkid.PortalID, senderID networkid.UserID, target networkid.MessageID) error {
	ul, err := n.login(loginID)
	if err != nil {
		return err
	}
	res := ul.QueueRemoteEvent(&simplevent.Receipt{
		EventMeta: meta(bridgev2.RemoteEventReadReceipt, ul, chatID, senderID, time.Time{}), LastTarget: target,
	})
	return resultError(res)
}

// Typing shows senderID typing for timeout.
func (n *Network) Typing(loginID networkid.UserLoginID, chatID networkid.PortalID, senderID networkid.UserID, timeout time.Duration) error {
	ul, err := n.login(loginID)
	if err != nil {
		return err
	}
	res := ul.QueueRemoteEvent(&simplevent.Typing{
		EventMeta: meta(bridgev2.RemoteEventTyping, ul, chatID, senderID, time.Time{}), Timeout: timeout,
	})
	return resultError(res)
}

func resultError(res bridgev2.EventHandlingResult) error {
	if !res.Success {
		if res.Error != nil {
			return res.Error
		}
		return errors.New("test connector: event wasn't handled")
	}
	return nil
}
