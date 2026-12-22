package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mdp/qrterminal"
	goqr "github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	waLog "go.mau.fi/whatsmeow/util/log"
)

const (
	qrCycle        = 160 * time.Second // whatsmeow shows 6 QR codes (60 s, then 20 s each) and then closes the login socket
	qrGap          = 3 * time.Minute   // pause between unused cycles, so an idle unpaired bridge does not reconnect all day
	minCycleGap    = 20 * time.Second  // never start cycles faster than this, whatever ends them
	codeMinLeft    = 2 * time.Minute   // a code issued with less left than this gets a fresh cycle first
	codeWait       = 25 * time.Second  // how long a request waits for a fresh cycle to show its first QR
	codeTimeout    = 20 * time.Second  // the PairPhone round trip
	codeWindow     = 15 * time.Minute
	codePerClient  = 5  // code requests per clientKey per codeWindow
	codePerWindow  = 12 // code requests from everybody per codeWindow (each one pushes a notification to a phone)
	codeCookie     = "paircode"
	codeDisplayAs  = "Chrome (Linux)" // WhatsApp accepts only "Browser (OS)" names it knows
	codeCookieLife = 10 * time.Minute
)

// phonePairer is the part of the WhatsApp client a phone code needs.
type phonePairer interface {
	IsPaired() bool
	PairPhone(ctx context.Context, phone string, showPushNotification bool, clientType whatsmeow.PairClientType, clientDisplayName string) (string, error)
}

// codeRequest is one browser's phone code. Only the browser holding tok sees the number and the code.
type codeRequest struct {
	tok        string
	phone, alt string // digits; alt is the same Brazilian number with or without the ninth digit
	code       string
	cycle      int
	failed     bool // WhatsApp refused it
	dead       bool // its cycle ended before the phone used it
}

// pairing is the unpaired client's QR cycle and the phone code issued in it. A code lives exactly as
// long as the cycle's login socket, so the cycle ending is what makes a code dead, not a clock.
type pairing struct {
	mu     sync.Mutex
	png    []byte
	gap    bool // a cycle ended unused and the next one has not started
	cycle  int  // counts cycles that showed a QR
	end    time.Time
	cancel context.CancelFunc
	wake   chan struct{} // starts the next cycle now instead of after qrGap
	cur    *codeRequest
	busy   bool
	sent   map[string][]time.Time // code requests per clientKey; "" is everybody
}

func newPairing() *pairing { return &pairing{wake: make(chan struct{}, 1)} }

var pairState = newPairing()

func (pr *pairing) qr() (png []byte, gap bool) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	return pr.png, pr.gap
}

// showQR records a QR of the running cycle; the first one starts the cycle's clock.
func (pr *pairing) showQR(png []byte, cancel context.CancelFunc, now time.Time) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	if pr.end.IsZero() {
		pr.cycle++
		pr.end, pr.cancel, pr.gap = now.Add(qrCycle), cancel, false
		select {
		case <-pr.wake: // a request asked for this cycle; it is here
		default:
		}
	}
	pr.png = png
}

// endCycle runs when the cycle's QR channel closes: the QR and any code issued in it stop working.
func (pr *pairing) endCycle(paired bool) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	pr.png, pr.end, pr.cancel, pr.gap = nil, time.Time{}, nil, !paired
	if paired {
		pr.cur = nil
	} else if pr.cur != nil && pr.cur.code != "" {
		pr.cur.code, pr.cur.dead = "", true
	}
}

// freshCycle returns a cycle with at least codeMinLeft to go, ending the running one or skipping
// the pause between cycles when needed. A cycle is only cancelled after its first QR: before that
// whatsmeow does not watch the context and the channel would never close.
func (pr *pairing) freshCycle(ctx context.Context, now func() time.Time) (int, bool) {
	pr.mu.Lock()
	if !pr.end.IsZero() && pr.end.Sub(now()) >= codeMinLeft {
		defer pr.mu.Unlock()
		return pr.cycle, true
	}
	old := pr.cycle
	select { // skip the pause after the cycle; showQR drains it once the next cycle is up
	case pr.wake <- struct{}{}:
	default:
	}
	if pr.cancel != nil {
		pr.cancel()
	}
	pr.mu.Unlock()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		pr.mu.Lock()
		id, live := pr.cycle, !pr.end.IsZero()
		pr.mu.Unlock()
		if id != old && live {
			return id, true
		}
		select {
		case <-ctx.Done():
			return 0, false
		case <-tick.C:
		}
	}
}

// allow counts a code request against the per-client and global windows.
func (pr *pairing) allow(who string, now time.Time) bool {
	if pr.sent == nil {
		pr.sent = make(map[string][]time.Time)
	}
	recent := func(k string) []time.Time {
		var keep []time.Time
		for _, t := range pr.sent[k] {
			if now.Sub(t) < codeWindow {
				keep = append(keep, t)
			}
		}
		if keep == nil {
			delete(pr.sent, k)
		} else {
			pr.sent[k] = keep
		}
		return keep
	}
	if len(recent("")) >= codePerWindow || len(recent(who)) >= codePerClient {
		return false
	}
	pr.sent[""] = append(pr.sent[""], now)
	pr.sent[who] = append(pr.sent[who], now)
	for k := range pr.sent { // ponytail: full sweep per request; requests are a few per window
		recent(k)
	}
	return true
}

// phoneDigits turns what a person types into an international number. Without a leading + (or 00),
// 10 or 11 digits are a Brazilian DDD and number, and a leading trunk 0 is dropped.
func phoneDigits(typed string) (string, bool) {
	s := strings.TrimSpace(typed)
	intl := strings.HasPrefix(s, "+") || strings.HasPrefix(s, "00")
	d := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
	if strings.HasPrefix(s, "00") {
		d = d[2:]
	}
	if !intl {
		d = strings.TrimLeft(d, "0")
		if len(d) == 10 || len(d) == 11 {
			d = "55" + d
		}
	}
	return d, len(d) >= 8 && len(d) <= 15 && d[0] != '0'
}

// altNine is the same Brazilian mobile with the ninth digit added or removed: WhatsApp registered
// many numbers before the ninth digit existed. "" when there is no other form.
func altNine(d string) string {
	if !strings.HasPrefix(d, "55") {
		return ""
	}
	switch {
	case len(d) == 13 && d[4] == '9' && d[5] >= '6':
		return d[:4] + d[5:]
	case len(d) == 12 && d[4] >= '6':
		return d[:4] + "9" + d[4:]
	}
	return ""
}

// request issues a phone code for the browser holding tok. again is "same" or "alt" to reuse that
// browser's number. It returns the flash code for the page.
func (pr *pairing) request(ctx context.Context, c phonePairer, who, tok, typed, again string, now func() time.Time) string {
	if c.IsPaired() {
		return "pcpaired"
	}
	pr.mu.Lock()
	var phone string
	switch mine := pr.cur != nil && pr.cur.tok == tok; {
	case again == "same" && mine:
		phone = pr.cur.phone
	case again == "alt" && mine:
		phone = pr.cur.alt
	case again == "":
		if d, ok := phoneDigits(typed); ok {
			phone = d
		}
	}
	switch {
	case phone == "":
		pr.mu.Unlock()
		return "pcnum"
	case pr.busy:
		pr.mu.Unlock()
		return "pcbusy"
	case !pr.allow(who, now()):
		pr.mu.Unlock()
		return "pcwait"
	}
	pr.busy = true
	pr.mu.Unlock()
	defer func() { pr.mu.Lock(); pr.busy = false; pr.mu.Unlock() }()

	wait, cancel := context.WithTimeout(ctx, codeWait)
	id, ok := pr.freshCycle(wait, now)
	cancel()
	if !ok {
		return "pcnoqr"
	}
	call, cancel := context.WithTimeout(ctx, codeTimeout)
	code, err := c.PairPhone(call, phone, true, whatsmeow.PairClientChrome, codeDisplayAs)
	cancel()

	pr.mu.Lock()
	defer pr.mu.Unlock()
	req := &codeRequest{tok: tok, phone: phone, alt: altNine(phone), cycle: id, failed: err != nil}
	pr.cur = req
	switch {
	case err != nil:
		logCodeFailure(err)
		return "pcfail"
	case pr.cycle != id || pr.end.IsZero():
		req.dead = true
		return ""
	}
	req.code = code
	return ""
}

// logCodeFailure never prints err itself: an IQError can carry the raw node, number included.
func logCodeFailure(err error) {
	var iq *whatsmeow.IQError
	switch {
	case errors.As(err, &iq):
		fmt.Printf("Phone code refused by WhatsApp (status %d)\n", iq.Code)
	case errors.Is(err, context.DeadlineExceeded):
		fmt.Println("Phone code request: no answer from WhatsApp")
	default:
		fmt.Printf("Phone code request failed (%T)\n", err)
	}
}

// codeView is the phone-code part of the page, for one browser.
type codeView struct {
	Code    string
	Last4   string
	Left    int    // seconds the code still has
	Alt     string // "sem o 9" or "com o 9" when the other form is worth a try
	Failed  bool
	Dead    bool // this browser's code stopped working (cycle ended, or a newer request replaced it)
	HasCode bool // this browser has a request, live or not
}

func (pr *pairing) view(tok string, now time.Time) codeView {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	cur := pr.cur
	if tok == "" {
		return codeView{}
	}
	if cur == nil || cur.tok != tok {
		return codeView{Dead: true, HasCode: true}
	}
	v := codeView{HasCode: true, Code: cur.code, Failed: cur.failed, Dead: cur.dead,
		Last4: cur.phone[max(0, len(cur.phone)-4):]}
	if cur.code != "" {
		v.Left = max(int(pr.end.Sub(now).Seconds()), 0)
	}
	if cur.alt != "" {
		v.Alt = "com o 9"
		if len(cur.alt) < len(cur.phone) {
			v.Alt = "sem o 9"
		}
	}
	return v
}

func newCodeToken() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// pairCode is POST /status/code. Like the QR it works before sign-in, so it has its own gate
// instead of panel.action: POST, capped body, same origin, and with no panel key a loopback Host
// (DNS rebinding cannot fake it). A code is only useful typed into the phone of the number it was
// asked for, the same proof of holding the phone that scanning the QR is.
func (p *panel) pairCode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, panelMaxBody)
	if !sameOrigin(r) || (!p.keyed() && !loopbackHost(r.Host)) || p.pairer == nil {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if r.FormValue("qr") != "" { // "show a new QR" between cycles
		p.pair.mu.Lock()
		if p.pair.gap {
			select {
			case p.pair.wake <- struct{}{}:
			default:
			}
		}
		p.pair.mu.Unlock()
		back(w, r, "")
		return
	}
	tok := ""
	if c, err := r.Cookie(codeCookie); err == nil && len(c.Value) == 32 {
		tok = c.Value
	}
	again := r.FormValue("again")
	if again == "" || tok == "" {
		tok = newCodeToken()
	}
	flash := p.pair.request(r.Context(), p.pairer, clientKey(r), tok, r.FormValue("phone"), again, p.now)
	if flash == "" || flash == "pcfail" { // a request reached WhatsApp: this browser may see it
		// #nosec G124 -- Secure is set whenever the request came over HTTPS; the panel also serves plain loopback
		http.SetCookie(w, &http.Cookie{Name: codeCookie, Value: tok, Path: "/status", MaxAge: int(codeCookieLife.Seconds()),
			HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"})
	}
	back(w, r, flash)
}

// pairLoop runs QR cycles until the phone pairs, by QR or by phone code (both end in the same
// success item). It returns false when pairing cannot happen (an outdated client): the process then
// stays up for reads.
func pairLoop(client *whatsmeow.Client, sup *connectionSupervisor, pr *pairing, log waLog.Logger) bool {
	for {
		start := time.Now()
		ctx, cancel := context.WithCancel(context.Background())
		qrChan, err := client.GetQRChannel(ctx)
		if err == nil {
			err = client.Connect()
		}
		if err != nil {
			cancel()
			log.Errorf("Failed to connect: %v", err)
			os.Exit(1)
		}
		paired := false
		for evt := range qrChan {
			switch evt.Event {
			case "code":
				fmt.Println("\nScan this QR code with your WhatsApp app:")
				qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
				png, _ := goqr.Encode(evt.Code, goqr.Medium, 512) // kept in memory only; the panel embeds it
				pr.showQR(png, cancel, time.Now())
			case "success":
				paired = true
			}
		}
		cancel()
		pr.endCycle(paired)
		if paired {
			return true
		}
		// whatsmeow closes the channel before it disconnects; connecting again first would be cut.
		for i := 0; i < 60 && client.IsConnected(); i++ {
			time.Sleep(100 * time.Millisecond)
		}
		client.Disconnect()
		select {
		case <-pr.wake:
		case <-time.After(qrGap):
		}
		if !sup.restartForNewQR(time.Sleep) {
			return false
		}
		time.Sleep(minCycleGap - time.Since(start))
	}
}
