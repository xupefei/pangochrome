package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"pangochrome/host/pangolin"
)

type request struct {
	ID             int64  `json:"id"`
	Cmd            string `json:"cmd"`
	ProfileID      string `json:"profileId"`
	Server         string `json:"server"`
	OrgID          string `json:"orgId"`
	SiteResourceID *int   `json:"siteResourceId"`
}

type reply struct {
	ID     int64  `json:"id"`
	OK     bool   `json:"ok"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

type stateEvent struct {
	Event string    `json:"event"`
	State stateView `json:"state"`
}

// The JSON types below follow docs/PROTOCOL.md.

type helloResult struct {
	Version string     `json:"version"`
	Proxy   proxyCreds `json:"proxy"`
}

type proxyCreds struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
}

type loginInfo struct {
	Code      string `json:"code"`
	URL       string `json:"url"`
	ExpiresAt int64  `json:"expiresAt"`
}

type exitNodeInfo struct {
	SiteResourceID int      `json:"siteResourceId"`
	Name           string   `json:"name"`
	SiteNames      []string `json:"siteNames"`
	Online         bool     `json:"online"`
}

type userView struct {
	Email string `json:"email"`
	Name  string `json:"name,omitempty"`
}

type exitNodeView struct {
	SiteResourceID int    `json:"siteResourceId"`
	Name           string `json:"name"`
	Active         bool   `json:"active"`
	// Connected is true when a WireGuard link to one of the exit node's
	// sites is up. Active can be true before that.
	Connected bool `json:"connected"`
}

type stateView struct {
	Phase    string         `json:"phase"`
	Server   string         `json:"server,omitempty"`
	User     *userView      `json:"user,omitempty"`
	Orgs     []pangolin.Org `json:"orgs"`
	OrgID    string         `json:"orgId,omitempty"`
	Login    *loginInfo     `json:"login,omitempty"`
	Error    string         `json:"error,omitempty"`
	Sites    []siteState    `json:"sites"`
	Routes   routes         `json:"routes"`
	ExitNode *exitNodeView  `json:"exitNode,omitempty"`
	// PublicResources is empty unless the tunnel runs, like Sites.
	PublicResources []publicResource `json:"publicResources"`
}

type publicResource struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type loginFlow struct {
	info   loginInfo
	cancel context.CancelFunc
}

type server struct {
	version   string
	baseDir   string
	out       *msgWriter
	proxy     *localProxy
	tun       *tunnel
	userAgent string

	// cmdMu runs commands that change state one at a time.
	cmdMu sync.Mutex
	// pushMu keeps state events in the order their states were built.
	pushMu sync.Mutex
	// reconcileMu stops two exit-node reconciles from overlapping.
	reconcileMu sync.Mutex

	mu          sync.Mutex
	store       *accountStore
	acct        *account
	orgs        []pangolin.Org
	login       *loginFlow
	lastErr     string
	gateways    map[int]pangolin.Gateway // last gateway list of acct.OrgID
	public      []publicResource         // public resources of acct.OrgID, loaded on connect
	lastSent    []byte
	exitRetryAt time.Time // no exit-node apply before this time
}

var errNotLoggedIn = errors.New("log in to Pangolin first")

const sessionEndedMessage = "Your Pangolin session ended. Log in again."

func (s *server) handle(req request) {
	// getState and listExitNodes come often and change nothing.
	if req.Cmd != "getState" && req.Cmd != "listExitNodes" {
		log.Printf("request %d: %s", req.ID, req.Cmd)
	}
	if changesState(req.Cmd) {
		s.cmdMu.Lock()
		defer s.cmdMu.Unlock()
	}
	result, err := s.dispatch(req)
	r := reply{ID: req.ID, OK: err == nil, Result: result}
	if err != nil {
		r.Error = sentence(err.Error())
		r.Result = nil
	} else if result == nil {
		r.Result = struct{}{}
	}
	if sendErr := s.out.send(r); sendErr != nil {
		log.Printf("send reply: %v", sendErr)
	}
	s.pushState()
}

func changesState(cmd string) bool {
	switch cmd {
	case "hello", "getState", "listExitNodes":
		return false
	}
	return true
}

// sentence turns a Go error string into UI text: capital first letter, full
// stop at the end.
func sentence(msg string) string {
	if msg == "" {
		return msg
	}
	r, size := utf8.DecodeRuneInString(msg)
	msg = string(unicode.ToUpper(r)) + msg[size:]
	if !strings.HasSuffix(msg, ".") {
		msg += "."
	}
	return msg
}

func (s *server) dispatch(req request) (any, error) {
	if req.Cmd != "hello" && s.currentStore() == nil {
		return nil, errors.New("send hello first")
	}
	switch req.Cmd {
	case "hello":
		return s.hello(req.ProfileID)
	case "getState":
		return s.state(), nil
	case "login":
		return s.startLogin(req.Server)
	case "cancelLogin":
		s.cancelLogin()
		return nil, nil
	case "logout":
		s.logout()
		return nil, nil
	case "selectOrg":
		return nil, s.selectOrg(req.OrgID)
	case "connect":
		return nil, s.connect()
	case "disconnect":
		s.setError("")
		s.tun.stop()
		return nil, nil
	case "listExitNodes":
		return s.listExitNodes()
	case "setExitNode":
		if req.SiteResourceID == nil {
			return nil, errors.New("siteResourceId is required")
		}
		return nil, s.setExitNode(*req.SiteResourceID)
	default:
		return nil, fmt.Errorf("unknown command %q", req.Cmd)
	}
}

func (s *server) currentStore() *accountStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store
}

func (s *server) setError(msg string) {
	s.mu.Lock()
	s.lastErr = sentence(msg)
	s.mu.Unlock()
}

// setErrorIfNone keeps a more specific error that is already set.
func (s *server) setErrorIfNone(msg string) {
	s.mu.Lock()
	if s.lastErr == "" {
		s.lastErr = sentence(msg)
	}
	s.mu.Unlock()
}

func (s *server) hello(profileID string) (any, error) {
	dir, err := profileDir(s.baseDir, profileID)
	if err != nil {
		return nil, err
	}
	store := newAccountStore(dir)
	s.mu.Lock()
	if s.store != nil && s.store.path != store.path {
		s.mu.Unlock()
		return nil, errors.New("this helper process already serves another browser profile")
	}
	s.store = &store
	acct, loadErr := store.load()
	s.acct = acct
	if loadErr != nil {
		s.lastErr = sentence(loadErr.Error())
	}
	s.mu.Unlock()

	if acct != nil && acct.SessionToken != "" {
		go s.refreshOrgs()
	}
	return helloResult{
		Version: s.version,
		Proxy: proxyCreds{
			Host:     "127.0.0.1",
			Port:     s.proxy.port(),
			Username: s.proxy.username,
			Password: s.proxy.password,
		},
	}, nil
}

func (s *server) client(acct *account) *pangolin.Client {
	return &pangolin.Client{Server: acct.Server, Token: acct.SessionToken, UserAgent: s.userAgent}
}

// copyAccount returns a copy that shares no map with a. Call it with s.mu
// held.
func copyAccount(a *account) *account {
	if a == nil {
		return nil
	}
	c := *a
	c.ExitNodes = maps.Clone(a.ExitNodes)
	return &c
}

// loggedIn returns a copy of the account, or an error when there is no
// usable session.
func (s *server) loggedIn() (account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.acct == nil || s.acct.SessionToken == "" {
		return account{}, errNotLoggedIn
	}
	return *copyAccount(s.acct), nil
}

// sameSession reports whether the account still has this session.
func (s *server) sameSession(token string) bool {
	return s.acct != nil && s.acct.SessionToken != "" && s.acct.SessionToken == token
}

func (s *server) refreshOrgs() {
	acct, err := s.loggedIn()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	orgs, err := s.client(&acct).ListOrgs(ctx, acct.UserID)
	switch {
	case pangolin.IsStatus(err, http.StatusUnauthorized):
		s.sessionEnded(acct.SessionToken)
	case err != nil:
		s.setError("Cannot load organisations: " + err.Error())
	default:
		s.mu.Lock()
		if s.sameSession(acct.SessionToken) {
			s.orgs = orgs
			// The user may have left the saved org.
			if !hasOrg(orgs, s.acct.OrgID) {
				s.acct.OrgID = ""
				if len(orgs) > 0 {
					s.acct.OrgID = orgs[0].OrgID
				}
				s.gateways = nil
				s.public = nil
				if err := s.store.save(s.acct); err != nil {
					log.Printf("save account: %v", err)
				}
			}
		}
		s.mu.Unlock()
	}
	s.pushState()
}

func deviceName() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "browser"
	}
	return host + " (Pangochrome)"
}

func (s *server) startLogin(rawServer string) (any, error) {
	serverURL, err := pangolin.NormalizeServer(rawServer)
	if err != nil {
		return nil, err
	}
	s.cancelLogin()
	s.tun.stop()

	c := &pangolin.Client{Server: serverURL, UserAgent: s.userAgent}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	code, err := c.StartDeviceLogin(ctx, deviceName())
	cancel()
	if err != nil {
		return nil, fmt.Errorf("cannot start the login: %w", err)
	}
	info := loginInfo{Code: code.Code, URL: c.ApprovalURL(code.Code), ExpiresAt: code.ExpiresAt.UnixMilli()}

	pollCtx, pollCancel := context.WithDeadline(context.Background(), code.ExpiresAt)
	flow := &loginFlow{info: info, cancel: pollCancel}
	s.mu.Lock()
	s.login = flow
	s.lastErr = ""
	s.mu.Unlock()
	go s.pollLogin(pollCtx, flow, c, code.Code)
	return info, nil
}

func (s *server) cancelLogin() {
	s.mu.Lock()
	flow := s.login
	s.login = nil
	s.mu.Unlock()
	if flow != nil {
		flow.cancel()
	}
}

func (s *server) pollLogin(ctx context.Context, flow *loginFlow, c *pangolin.Client, code string) {
	defer flow.cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.endLogin(flow, "The login code expired. Start the login again.")
			return
		case <-ticker.C:
		}
		token, err := c.PollDeviceLogin(ctx, code)
		if errors.Is(err, pangolin.ErrCodeExpired) {
			s.endLogin(flow, "The login code expired. Start the login again.")
			return
		}
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("poll login: %v", err)
			}
			continue
		}
		if token == "" {
			continue
		}
		c.Token = token
		msg := ""
		if err := s.finishLogin(flow, c); err != nil {
			msg = "Login failed: " + err.Error()
		}
		s.endLogin(flow, msg)
		return
	}
}

// endLogin clears the login flow if it is still the current one.
func (s *server) endLogin(flow *loginFlow, errMsg string) {
	s.mu.Lock()
	if s.login == flow {
		s.login = nil
		if errMsg != "" {
			s.lastErr = sentence(errMsg)
		}
	}
	s.mu.Unlock()
	s.pushState()
}

// finishLogin turns an approved login into a saved account. If the user
// cancelled or logged out meanwhile, it discards the new session instead.
func (s *server) finishLogin(flow *loginFlow, c *pangolin.Client) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	user, err := c.GetUser(ctx)
	if err != nil {
		return err
	}
	orgs, err := c.ListOrgs(ctx, user.UserID)
	if err != nil {
		return err
	}

	s.mu.Lock()
	prev := copyAccount(s.acct)
	s.mu.Unlock()
	same := prev != nil && prev.Server == c.Server && prev.UserID == user.UserID

	// Reuse this profile's device when the same user logs in again, so the
	// server does not collect stale devices.
	var creds pangolin.OlmCredentials
	if same && prev.Olm.ID != "" {
		exists, err := c.OlmExists(ctx, user.UserID, prev.Olm.ID)
		if err != nil {
			return err
		}
		if exists {
			creds = prev.Olm
		}
	}
	if creds.ID == "" {
		creds, err = c.CreateOlm(ctx, user.UserID, deviceName())
		if err != nil {
			return fmt.Errorf("cannot register this browser as a device: %w", err)
		}
	}

	acct := &account{
		Server:       c.Server,
		SessionToken: c.Token,
		UserID:       user.UserID,
		Email:        user.Email,
		Olm:          creds,
	}
	if user.Name != nil {
		acct.Name = *user.Name
	}
	if same {
		acct.ExitNodes = prev.ExitNodes
		acct.OrgID = prev.OrgID
	}
	if creds.ID == prev.olmID() {
		acct.WireGuardKey = prev.WireGuardKey
	}
	if !hasOrg(orgs, acct.OrgID) {
		acct.OrgID = ""
		if len(orgs) > 0 {
			acct.OrgID = orgs[0].OrgID
		}
	}

	s.mu.Lock()
	if s.login != flow {
		s.mu.Unlock()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = c.Logout(ctx)
		}()
		return nil
	}
	defer s.mu.Unlock()
	if err := s.store.save(acct); err != nil {
		return fmt.Errorf("cannot save the login: %w", err)
	}
	s.acct = acct
	s.orgs = orgs
	s.gateways = nil
	s.public = nil
	s.exitRetryAt = time.Time{}
	return nil
}

func hasOrg(orgs []pangolin.Org, id string) bool {
	for _, o := range orgs {
		if o.OrgID == id {
			return true
		}
	}
	return false
}

// sessionEnded forgets the session if it is still token, and stops the
// tunnel. The server, user and device stay for the next login.
func (s *server) sessionEnded(token string) {
	s.mu.Lock()
	if !s.sameSession(token) {
		s.mu.Unlock()
		return
	}
	s.acct.SessionToken = ""
	if err := s.store.save(s.acct); err != nil {
		log.Printf("save account: %v", err)
	}
	s.lastErr = sessionEndedMessage
	s.mu.Unlock()
	log.Printf("session ended: the server refused the session token")
	go func() {
		s.tun.stop()
		s.pushState()
	}()
}

// onTunnelAuthError runs when olm's token request was refused. olm can
// also see this for its own cached token, so the session is checked first.
func (s *server) onTunnelAuthError() {
	acct, err := s.loggedIn()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err = s.client(&acct).GetUser(ctx)
	if pangolin.IsStatus(err, http.StatusUnauthorized) {
		s.sessionEnded(acct.SessionToken)
	} else {
		s.setError("The server refused the tunnel. Turn the connection off and on to try again.")
	}
	s.pushState()
}

// logout ends the session on the server and forgets it. The device
// registration stays, so the next login of the same user reuses it.
func (s *server) logout() {
	s.cancelLogin()
	s.tun.stop()
	s.mu.Lock()
	acct := copyAccount(s.acct)
	if s.acct != nil {
		s.acct.SessionToken = ""
		if err := s.store.save(s.acct); err != nil {
			log.Printf("save account: %v", err)
		}
	}
	s.orgs = nil
	s.gateways = nil
	s.public = nil
	s.lastErr = ""
	s.mu.Unlock()
	if acct != nil && acct.SessionToken != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := s.client(acct).Logout(ctx); err != nil {
			log.Printf("server logout: %v", err)
		}
		cancel()
	}
}

func (s *server) selectOrg(orgID string) error {
	s.mu.Lock()
	if s.acct == nil || s.acct.SessionToken == "" {
		s.mu.Unlock()
		return errNotLoggedIn
	}
	if !hasOrg(s.orgs, orgID) {
		s.mu.Unlock()
		return errors.New("you are not a member of that organisation")
	}
	changed := s.acct.OrgID != orgID
	s.acct.OrgID = orgID
	s.gateways = nil
	s.public = nil
	s.exitRetryAt = time.Time{}
	s.lastErr = ""
	err := s.store.save(s.acct)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if changed && s.tun.isRunning() {
		s.tun.stop()
		return s.connect()
	}
	return nil
}

func (s *server) connect() error {
	acct, err := s.loggedIn()
	if err != nil {
		return err
	}
	if acct.OrgID == "" {
		return errors.New("choose an organisation first")
	}
	key, err := s.wireGuardKey(acct.SessionToken)
	if err != nil {
		return err
	}
	s.setError("")
	if err := s.tun.start(tunnelConfig{
		Server:     acct.Server,
		OlmID:      acct.Olm.ID,
		OlmSecret:  acct.Olm.Secret,
		UserToken:  acct.SessionToken,
		OrgID:      acct.OrgID,
		PrivateKey: key,
	}); err != nil {
		return err
	}
	go s.refreshPublicResources()
	return nil
}

// refreshPublicResources loads the public resources of the current org for
// the site list.
func (s *server) refreshPublicResources() {
	acct, err := s.loggedIn()
	if err != nil || acct.OrgID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	list, err := s.client(&acct).ListPublicResources(ctx, acct.OrgID)
	if pangolin.IsStatus(err, http.StatusUnauthorized) {
		s.sessionEnded(acct.SessionToken)
		return
	}
	if err != nil {
		// The list only adds links to the site list, so it sets no error.
		log.Printf("list public resources: %v", err)
		return
	}
	public := make([]publicResource, 0, len(list))
	for _, r := range list {
		public = append(public, publicResource{Name: r.Name, URL: r.URL})
	}
	s.mu.Lock()
	if s.sameSession(acct.SessionToken) && s.acct.OrgID == acct.OrgID {
		s.public = public
	}
	s.mu.Unlock()
	s.pushState()
}

// wireGuardKey returns the device's saved WireGuard private key, and creates
// and saves one when there is none. With a new key on every connect the
// server clears the client's session each time, including the endpoint that
// the relay learned for it.
func (s *server) wireGuardKey(token string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.sameSession(token) {
		return "", errors.New("the session changed, try again")
	}
	if _, err := wgtypes.ParseKey(s.acct.WireGuardKey); err == nil {
		return s.acct.WireGuardKey, nil
	}
	k, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		return "", err
	}
	s.acct.WireGuardKey = k.String()
	if err := s.store.save(s.acct); err != nil {
		return "", fmt.Errorf("cannot save the WireGuard key: %w", err)
	}
	return s.acct.WireGuardKey, nil
}

// fetchGateways loads the gateway list of the current org and caches it.
func (s *server) fetchGateways() (map[int]pangolin.Gateway, error) {
	acct, err := s.loggedIn()
	if err != nil {
		return nil, err
	}
	if acct.OrgID == "" {
		return nil, errors.New("choose an organisation first")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	list, err := s.client(&acct).ListGateways(ctx, acct.OrgID)
	if err != nil {
		if pangolin.IsStatus(err, http.StatusUnauthorized) {
			s.sessionEnded(acct.SessionToken)
		}
		return nil, err
	}
	byID := make(map[int]pangolin.Gateway, len(list))
	for _, g := range list {
		byID[g.SiteResourceID] = g
	}
	s.mu.Lock()
	if s.sameSession(acct.SessionToken) && s.acct.OrgID == acct.OrgID {
		s.gateways = byID
	}
	s.mu.Unlock()
	return byID, nil
}

// gateway returns a gateway of the current org from the cache, or fetches
// the list when it is not cached.
func (s *server) gateway(id int) (pangolin.Gateway, error) {
	s.mu.Lock()
	gw, ok := s.gateways[id]
	s.mu.Unlock()
	if ok {
		return gw, nil
	}
	byID, err := s.fetchGateways()
	if err != nil {
		return pangolin.Gateway{}, err
	}
	if gw, ok = byID[id]; !ok {
		return pangolin.Gateway{}, errors.New("that exit node is not available")
	}
	return gw, nil
}

func (s *server) listExitNodes() (any, error) {
	byID, err := s.fetchGateways()
	if err != nil {
		return nil, err
	}
	out := make([]exitNodeInfo, 0, len(byID))
	for _, g := range byID {
		online := false
		for _, on := range g.SiteOnlines {
			online = online || on
		}
		names := g.SiteNames
		if names == nil {
			names = []string{}
		}
		out = append(out, exitNodeInfo{SiteResourceID: g.SiteResourceID, Name: g.Name, SiteNames: names, Online: online})
	}
	sortExitNodes(out)
	return out, nil
}

// setExitNode saves the exit-node choice of the current org. The reconcile
// applies it to the tunnel.
func (s *server) setExitNode(id int) error {
	if id < 0 {
		return errors.New("invalid exit node")
	}
	acct, err := s.loggedIn()
	if err != nil {
		return err
	}
	var gw pangolin.Gateway
	if id != 0 {
		if gw, err = s.gateway(id); err != nil {
			return err
		}
	}

	s.mu.Lock()
	if !s.sameSession(acct.SessionToken) || s.acct.OrgID != acct.OrgID {
		s.mu.Unlock()
		return errors.New("the organisation changed, try again")
	}
	if s.acct.ExitNodes == nil {
		s.acct.ExitNodes = map[string]exitNodeChoice{}
	}
	if id == 0 {
		delete(s.acct.ExitNodes, acct.OrgID)
	} else {
		s.acct.ExitNodes[acct.OrgID] = exitNodeChoice{SiteResourceID: id, Name: gw.Name}
	}
	s.lastErr = ""
	s.exitRetryAt = time.Time{}
	err = s.store.save(s.acct)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.reconcileExitNode()
	return nil
}

// After a failed apply, the reconcile waits this long before it tries again.
const exitNodeRetry = 15 * time.Second

// reconcileExitNode makes the tunnel's gateway match the saved choice. It
// runs on every status tick, so it also repairs a gateway that the server
// turned off, and applies the choice after every (re)connect.
func (s *server) reconcileExitNode() {
	if !s.reconcileMu.TryLock() {
		return
	}
	defer s.reconcileMu.Unlock()

	acct, err := s.loggedIn()
	if err != nil {
		return
	}
	gs := s.tun.gatewayState()
	if !gs.registered {
		return
	}
	want := acct.ExitNodes[acct.OrgID].SiteResourceID
	if want == 0 {
		if gs.active {
			if err := s.tun.clearExitNode(); err != nil {
				s.setError("Cannot turn off the exit node: " + err.Error())
			}
		}
		return
	}
	if gs.active && gs.id == want {
		return
	}

	s.mu.Lock()
	wait := time.Now().Before(s.exitRetryAt)
	s.mu.Unlock()
	if wait {
		return
	}
	err = s.applyExitNode(want, gs.trackedSites)
	if err != nil {
		s.mu.Lock()
		s.exitRetryAt = time.Now().Add(exitNodeRetry)
		s.mu.Unlock()
		s.setError("Cannot turn on the exit node: " + err.Error())
	}
}

func (s *server) applyExitNode(id int, tracked map[int]bool) error {
	gw, err := s.gateway(id)
	if err != nil {
		return err
	}
	// olm rejects the whole selection if one site is not a connected peer.
	var siteIDs []int
	for _, sid := range gw.SiteIDs {
		if tracked[sid] {
			siteIDs = append(siteIDs, sid)
		}
	}
	if len(siteIDs) == 0 {
		return errors.New("none of its sites is connected")
	}
	return s.tun.selectExitNode(gw.SiteResourceID, siteIDs)
}

func (s *server) state() stateView {
	return s.stateFrom(s.tun.status())
}

// stateFrom builds the state from a tunnel status, so tests can pass one.
func (s *server) stateFrom(ts tunnelStatus) stateView {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := stateView{
		Orgs:            []pangolin.Org{},
		Sites:           []siteState{},
		Routes:          routes{Hosts: []string{}, CIDRs: []string{}},
		Error:           s.lastErr,
		PublicResources: []publicResource{},
	}
	if s.acct != nil {
		v.Server = s.acct.Server
		if s.acct.Email != "" {
			v.User = &userView{Email: s.acct.Email, Name: s.acct.Name}
		}
	}
	switch {
	case s.login != nil:
		v.Phase = "loggingIn"
		info := s.login.info
		v.Login = &info
	case s.acct == nil || s.acct.SessionToken == "":
		v.Phase = "loggedOut"
	case !ts.running:
		v.Phase = "disconnected"
	case !ts.registered:
		v.Phase = "connecting"
	default:
		v.Phase = "connected"
	}
	// The choice is reported in every phase, so that the extension keeps
	// failing closed for all traffic after a session ends.
	if s.acct != nil {
		if choice := s.acct.ExitNodes[s.acct.OrgID]; choice.SiteResourceID != 0 {
			id := choice.SiteResourceID
			v.ExitNode = &exitNodeView{
				SiteResourceID: id,
				Name:           choice.Name,
				Active:         v.Phase == "connected" && ts.gatewayActive && ts.gatewayID == id,
			}
			v.ExitNode.Connected = v.ExitNode.Active && ts.gatewayLinked
		}
	}
	if v.Phase == "loggedOut" || v.Phase == "loggingIn" {
		return v
	}
	if s.orgs != nil {
		v.Orgs = s.orgs
	}
	v.OrgID = s.acct.OrgID
	if ts.running {
		v.Sites = ts.sites
		if s.public != nil {
			v.PublicResources = s.public
		}
		if v.Error == "" {
			v.Error = sentence(ts.olmError)
		}
	}
	if v.Phase == "connected" {
		v.Routes = ts.routes
	}
	return v
}

// pushState sends a state event when the state differs from the last one
// sent.
func (s *server) pushState() {
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	if s.currentStore() == nil {
		return
	}
	b, err := json.Marshal(stateEvent{Event: "state", State: s.state()})
	if err != nil {
		return
	}
	s.mu.Lock()
	same := bytes.Equal(b, s.lastSent)
	s.lastSent = b
	s.mu.Unlock()
	if same {
		return
	}
	if err := s.out.sendRaw(b); err != nil {
		log.Printf("send state: %v", err)
	}
}
