// Package musepage drives one muse.ai chat tab. Everything muse-mcp knows
// about the muse.ai page (selectors, in-page scripts, text it looks for) lives
// in this package (this file for the chat, login.go for the login), so a site
// change is a small fix. The facts were verified
// against the live site on 2026-10-29; see docs/design.md §3.
package musepage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

const (
	selInput       = `textarea`
	selHydration   = `[data-hatch-shell-hydration-state]`
	selStop        = `button[aria-label*="Stop" i]`
	selAgentBubble = `div[class*="hatch-agent-bubble-bg"]`
	selResultImage = `[data-testid="hatch-chat-attachment-presentation-image"] img`
	// The chat shows a small preview inside a button; the button opens a
	// viewer, which loads the original.
	selViewer      = `[data-hatch-media-lightbox="true"]`
	selCloseViewer = `button[aria-label="Close"]`
	selResultVideo = `[data-testid="hatch-chat-attachment-presentation-video"] video` // other <video>s on the page are decoration
	selResultAudio = `[data-testid="hatch-chat-attachment-presentation-audio"]`       // a player card; no <audio> until Play
	// The chat's title is the first line of the chat switcher; muse shows
	// "Thread" until it has named the chat. In a wide window there is no
	// switcher: the side chats always show, and the open chat's row has the
	// title.
	selChatTitle     = `[data-testid="hatch-chat-switcher-trigger"]`
	titlePlaceholder = "Thread"
	selAttachment    = `[data-testid^="hatch-chat-attachment-presentation-"]`
	selPlay          = `button[aria-label="Play"]`
	// An approval card in this chat. muse also puts a summary card ("A task
	// needs review") above the composer of every chat while any task, in any
	// chat, waits for approval; it carries data-hatch-background-approval-surface
	// and is not this chat's approval, so it is left out.
	selApprovalCard = `[data-testid="hatch-inline-approval-card"]:not([data-hatch-background-approval-surface="true"])`
	// Every approval card, the background summary included: Send never presses
	// a button inside any of them.
	selAnyApprovalCard = `[data-testid="hatch-inline-approval-card"]`
	selFileInput       = `input[type="file"]`
	selRemoveChip      = `button[aria-label="Remove attachment"]`
	// The chat switcher opens the side-chats panel. The open chat's row has
	// aria-current="page"; its "More thread actions" button opens a menu with
	// Pin, Rename, Archive and Delete. Rows carry no chat ID.
	selChatLoading = `[data-testid="chat-empty-loading"]`
	selSidePanel   = `[data-testid="hatch-side-chats-panel-shell"]`
	selCurrentRow  = `[data-testid="hatch-thread-row"][aria-current="page"]`
	selRowMenu     = `button[aria-label="More thread actions"]`
)

// loggedOutTexts are the headings of muse's login page: the plain one, and the
// one that offers the account this browser was logged in to before.
var loggedOutTexts = []string{"Log in or create an account", "Log into Muse"}

var stallTexts = []string{"Still sending", "Connecting..."}

// Button labels inside an approval card, matched on trimmed text. The approve
// labels are unverified (no approval appeared in the spike), so an unmatched
// card fails loudly instead of guessing.
var (
	denyLabels    = `^(deny|decline|reject|don.t allow)$`
	approveLabels = `^(approve|allow|confirm|yes|continue)$`
)

var (
	ErrLoggedOut = errors.New("muse.ai is showing its login page")
	ErrNotReady  = errors.New("the muse.ai page did not become ready")
	ErrNoButton  = errors.New("no matching button on the muse approval card; the card was left untouched")
	// ErrChatUnavailable: muse shows "Something went wrong" instead of the
	// chat, as it does for a chat that was deleted.
	ErrChatUnavailable = errors.New(`muse can't open this chat (it shows "Something went wrong"); it may have been deleted in muse already`)
)

// Image is a result image, video or audio clip muse posted in the chat. An
// audio clip has no URL until it is played, so its Src is "audio:<n>", the
// clip's position on the page; Download understands it.
type Image struct {
	Src    string `json:"src"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// Approval is a pending "may I act on your behalf?" card.
type Approval struct {
	Text string `json:"text"`
}

// State is one snapshot of the chat page.
type State struct {
	URL        string    `json:"url"`
	Ready      bool      `json:"ready"`
	LoggedOut  bool      `json:"loggedOut"`
	Busy       bool      `json:"busy"`
	Stalled    bool      `json:"stalled"`
	AgentTexts []string  `json:"agentTexts"`
	Images     []Image   `json:"images"`
	Videos     []Image   `json:"videos"`
	Audios     []Image   `json:"audios"`
	Title      string    `json:"title"` // empty until muse names the chat
	Approval   *Approval `json:"approval"`
}

func NewChatURL(base string) string    { return strings.TrimRight(base, "/") + "/thread/new" }
func ThreadURL(base, id string) string { return strings.TrimRight(base, "/") + "/thread/" + id }

var threadRE = regexp.MustCompile(`^/thread/([0-9a-fA-F-]{36})/?$`)

// ThreadID extracts the chat UUID from a /thread/<uuid> URL.
func ThreadID(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	m := threadRE.FindStringSubmatch(u.Path)
	if m == nil {
		return "", false
	}
	return m[1], true
}

func q(s string) string { b, _ := json.Marshal(s); return string(b) }

var snapshotJS = fmt.Sprintf(`(() => {
  const body = document.body ? document.body.innerText : '';
  const input = document.querySelector(%[1]s);
  const hyd = document.querySelector(%[2]s);
  const card = %[9]s;
  return {
    url: location.href,
    ready: document.readyState === 'complete' && !!input
      && (!hyd || hyd.getAttribute('data-hatch-shell-hydration-state') === 'hydrated')
      && !body.includes('Connecting...'),
    loggedOut: !input && %[7]s.some(t => body.includes(t)),
    busy: !!document.querySelector(%[3]s),
    stalled: %[8]s.some(t => body.includes(t)),
    agentTexts: [...document.querySelectorAll(%[4]s)].filter(b => !b.closest(%[11]s)).map(b => (b.innerText || '').trim()),
    images: [...document.querySelectorAll(%[5]s)].map(i => ({
      src: i.currentSrc || i.src || '', width: i.naturalWidth || 0, height: i.naturalHeight || 0 })),
    videos: [...document.querySelectorAll(%[10]s)].map(v => ({
      src: v.currentSrc || v.src || '', width: v.videoWidth || 0, height: v.videoHeight || 0 })),
    audios: [...document.querySelectorAll(%[12]s)].map((a, i) => ({ src: 'audio:' + i, width: 0, height: 0 })),
    approval: card ? { text: (card.innerText || '').trim() } : null,
    title: (() => {
      const t = document.querySelector(%[13]s);
      const row = document.querySelector(%[15]s);
      const line = t ? (t.innerText || '').split('\n')[0].trim() : row ? row.title.trim() : '';
      return line === %[14]s ? '' : line;
    })(),
  };
})()`, q(selInput), q(selHydration), q(selStop), q(selAgentBubble), q(selResultImage),
	q(selApprovalCard), mustJSON(loggedOutTexts), mustJSON(stallTexts), pendingCardJS, q(selResultVideo), q(selAttachment), q(selResultAudio),
	q(selChatTitle), q(titlePlaceholder), q(selCurrentRow+" span[title]"))

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// pendingCardJS finds the newest approval card that still has an enabled
// button. A decided card can stay in the chat with its buttons disabled.
var pendingCardJS = fmt.Sprintf(`[...document.querySelectorAll(%s)].reverse().find(c =>
    [...c.querySelectorAll('button,[role=button]')].some(b => !b.disabled && b.getAttribute('aria-disabled') !== 'true'))`,
	q(selApprovalCard))

// Snapshot reads the page state. It can fail transiently while a page loads.
func Snapshot(ctx context.Context) (State, error) {
	return chromedp.Run(ctx, chromedp.Evaluate[State](snapshotJS))
}

// Open navigates to url and waits until the chat is ready to type into.
func Open(ctx context.Context, url string, timeout time.Duration) (State, error) {
	if err := chromedp.Do(ctx, chromedp.Navigate(url)); err != nil {
		return State{}, fmt.Errorf("opening %s: %w", url, err)
	}
	deadline := time.Now().Add(timeout)
	var s State
	for time.Now().Before(deadline) {
		var err error
		if s, err = Snapshot(ctx); err == nil {
			if s.LoggedOut {
				return s, ErrLoggedOut
			}
			if s.Ready {
				return s, nil
			}
		}
		if err := sleep(ctx, 250*time.Millisecond); err != nil {
			return s, err
		}
	}
	return s, ErrNotReady
}

// Attach puts files on the composer in one go (order is kept) and waits until
// muse shows a chip for each.
func Attach(ctx context.Context, files []string) error {
	if len(files) == 0 {
		return nil
	}
	before, err := chromedp.Run(ctx, chromedp.Evaluate[int](fmt.Sprintf(`document.querySelectorAll(%s).length`, q(selRemoveChip))))
	if err != nil {
		return err
	}
	if err := putFiles(ctx, files); err != nil {
		return fmt.Errorf("attaching files: %w", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		n, err := chromedp.Run(ctx, chromedp.Evaluate[int](fmt.Sprintf(`document.querySelectorAll(%s).length`, q(selRemoveChip))))
		if err == nil && n >= before+len(files) {
			return nil
		}
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("muse did not accept the %d attached file(s)", len(files))
}

// attachChunk is how many bytes of a file go to the page per CDP call.
const attachChunk = 512 << 10

// Attachments are read whole and held in the page until they are set on the
// input, so their size is capped well above what muse takes for a reference.
const (
	maxAttachFile  = 100 << 20
	maxAttachTotal = 200 << 20
)

// putFiles reads the files here and hands their bytes to the page, which
// builds File objects and sets them on muse's file input. CDP's
// SetFileInputFiles takes paths on the browser's machine, so it fails when the
// browser runs elsewhere (a cdp: URL or a provider such as ShardX); sending the
// bytes works for a local and a remote browser alike.
func putFiles(ctx context.Context, files []string) error {
	paused, err := chromedp.Run(ctx, chromedp.Evaluate[bool](composerPausedJS))
	if err != nil {
		return err
	}
	if paused {
		return ErrComposerPaused
	}
	var total int64
	for _, path := range files {
		fi, err := os.Stat(path)
		if err != nil {
			return err
		}
		if fi.Size() > maxAttachFile {
			return fmt.Errorf("%s is %d MB; attachments can be at most %d MB each", filepath.Base(path), fi.Size()>>20, maxAttachFile>>20)
		}
		if total += fi.Size(); total > maxAttachTotal {
			return fmt.Errorf("the attachments add up to more than %d MB", maxAttachTotal>>20)
		}
	}
	if _, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(window.__museAttach = [], true)`)); err != nil {
		return err
	}
	for i, path := range files {
		data, err := readCapped(path, maxAttachFile)
		if err != nil {
			return err
		}
		typ := mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))
		if typ == "" {
			typ = http.DetectContentType(data)
		}
		head := fmt.Sprintf(`(window.__museAttach[%d] = {name: %s, type: %s, parts: []}, true)`, i, q(filepath.Base(path)), q(typ))
		if _, err := chromedp.Run(ctx, chromedp.Evaluate[bool](head)); err != nil {
			return err
		}
		for off := 0; off < len(data); off += attachChunk {
			end := min(off+attachChunk, len(data))
			js := fmt.Sprintf(`(window.__museAttach[%d].parts.push(%q), true)`, i, base64.StdEncoding.EncodeToString(data[off:end]))
			if _, err := chromedp.Run(ctx, chromedp.Evaluate[bool](js)); err != nil {
				return err
			}
		}
	}
	res, err := chromedp.Run(ctx, chromedp.Evaluate[string](setFilesJS))
	if err != nil {
		return err
	}
	switch res {
	case "ok":
	case "paused":
		return ErrComposerPaused
	default:
		return errors.New(res)
	}
	return nil
}

// ErrComposerPaused: muse locks a chat's composer (and its file input) while
// an approval in that chat waits for an answer.
var ErrComposerPaused = errors.New("muse has paused this chat until its waiting approval is answered: allow or deny it in muse.ai, then try again")

// Only the disabled file input says so: muse sets
// data-hatch-composer-lock-status="true" on every chat, paused or not.
var composerPausedJS = fmt.Sprintf(`(() => {
  const input = document.querySelector(%s);
  return !!(input && input.disabled);
})()`, q(selFileInput))

// readCapped reads a file but never more than limit bytes, even if the file
// grew after its size was checked.
func readCapped(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than %d MB; attachments can be at most %d MB each", filepath.Base(path), limit>>20, limit>>20)
	}
	return data, nil
}

// setFilesJS turns window.__museAttach into Files on the file input and fires
// the events muse listens for.
var setFilesJS = fmt.Sprintf(`(() => {
  const list = window.__museAttach || [];
  delete window.__museAttach;
  const input = document.querySelector(%s);
  if (!input) return 'muse has no file input on this page';
  if (input.disabled) return 'paused';
  const dt = new DataTransfer();
  for (const f of list) {
    const parts = f.parts.map(b => Uint8Array.from(atob(b), c => c.charCodeAt(0)));
    f.parts = null;
    dt.items.add(new File(parts, f.name, {type: f.type}));
  }
  input.files = dt.files;
  input.dispatchEvent(new Event('input', {bubbles: true}));
  input.dispatchEvent(new Event('change', {bubbles: true}));
  return 'ok';
})()`, q(selFileInput))

// clickSendJS looks for the send button near the chat box (muse's is within
// 5 levels of the textarea), never inside an approval card: a card button
// like "Send email" is an approval, not the composer.
var clickSendJS = fmt.Sprintf(`(() => {
  const isSend = b => b.offsetParent !== null && !b.closest(%s)
    && /send/i.test((b.getAttribute('aria-label') || '') + ' ' + (b.getAttribute('data-testid') || ''));
  let b = null;
  for (let n = document.querySelector(%s), i = 0; n && !b && i < 7; n = n.parentElement, i++) {
    b = [...n.querySelectorAll('button,[role=button]')].find(isSend);
  }
  if (!b) return 'missing';
  if (b.disabled || b.getAttribute('aria-disabled') === 'true') return 'disabled';
  b.click();
  return 'clicked';
})()`, q(selAnyApprovalCard), q(selInput))

var inputEmptyJS = fmt.Sprintf(`!(document.querySelector(%s) || {value: ''}).value`, q(selInput))

// Send types text into the composer and sends it. The send button can stay
// disabled while attachments upload, so it is retried for up to 30s.
func Send(ctx context.Context, text string) error {
	fill := fmt.Sprintf(`(() => {
  const ta = document.querySelector(%s);
  if (!ta) return false;
  ta.focus();
  Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set.call(ta, %s);
  ta.dispatchEvent(new Event('input', { bubbles: true }));
  return true;
})()`, q(selInput), q(text))
	ok, err := chromedp.Run(ctx, chromedp.Evaluate[bool](fill))
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("muse chat box not found")
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		res, err := chromedp.Run(ctx, chromedp.Evaluate[string](clickSendJS))
		if err != nil {
			return err
		}
		if res == "clicked" {
			return waitEmpty(ctx)
		}
		if res == "missing" {
			break
		}
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
	// No send button to click: press Enter, but only in the chat box, so the
	// key can never land on a focused approval-card button.
	focused, err := chromedp.Run(ctx, chromedp.Evaluate[bool](focusInputJS))
	if err != nil {
		return err
	}
	if !focused {
		return errors.New("muse chat box could not take the focus to send")
	}
	if err := chromedp.Do(ctx, chromedp.KeyEvent(kb.Enter)); err != nil {
		return err
	}
	return waitEmpty(ctx)
}

var focusInputJS = fmt.Sprintf(`(() => {
  const t = document.querySelector(%s);
  if (!t) return false;
  t.focus();
  return document.activeElement === t;
})()`, q(selInput))

func waitEmpty(ctx context.Context) error {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		empty, err := chromedp.Run(ctx, chromedp.Evaluate[bool](inputEmptyJS))
		if err == nil && empty {
			return nil
		}
		if err := sleep(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
	return errors.New("message was not sent (the chat box still has text)")
}

const toBase64JS = `async src => {
  const u = new Uint8Array(await (await (await fetch(src)).blob()).arrayBuffer());
  let s = '';
  for (let i = 0; i < u.length; i += 0x8000) s += String.fromCharCode.apply(null, u.subarray(i, i + 0x8000));
  return btoa(s);
}`

// audioSrcJS clicks Play on audio clip n and returns the blob URL muse loads
// into its page-wide player, which it pauses at once.
var audioSrcJS = fmt.Sprintf(`async n => {
  const card = document.querySelectorAll(%s)[n];
  const play = card && card.querySelector(%s);
  if (!play) return '';
  const srcOf = a => a.currentSrc || a.src || '';
  const before = new Set([...document.querySelectorAll('audio')].map(srcOf));
  play.click();
  for (let t = 0; t < 100; t++) {
    await new Promise(r => setTimeout(r, 100));
    const a = [...document.querySelectorAll('audio')].find(a => srcOf(a).startsWith('blob:') && (!before.has(srcOf(a)) || !a.paused));
    if (a) { a.pause(); return srcOf(a); }
  }
  return '';
}`, q(selResultAudio), q(selPlay))

// Download fetches a result video or audio clip from inside the page (see
// DownloadImage for images). Videos have blob: URLs; an audio clip
// ("audio:<n>") is played to get one.
func Download(ctx context.Context, src string) ([]byte, error) {
	srcJS := q(src)
	if rest, ok := strings.CutPrefix(src, "audio:"); ok {
		n, err := strconv.Atoi(rest)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("bad audio clip %q", src)
		}
		srcJS = fmt.Sprintf(`await (%s)(%d)`, audioSrcJS, n)
	}
	js := fmt.Sprintf(`(async () => {
  const src = %s;
  if (!src) throw new Error('muse did not load the audio clip');
  return (%s)(src);
})()`, srcJS, toBase64JS)
	b64, err := chromedp.Run(ctx, chromedp.Evaluate[string](js, chromedp.EvalAwaitPromise))
	if err != nil {
		return nil, fmt.Errorf("downloading the clip: %w", err)
	}
	return base64.StdEncoding.DecodeString(b64)
}

// fullImageJS opens the result image whose preview is at src, reads the
// original as base64 (full: true) and closes the viewer again. When the
// original can't be had within waitMs it returns the preview (full: false).
// An image that is not a button has no viewer: the chat already shows the
// original.
var fullImageJS = fmt.Sprintf(`async (src, waitMs) => {
  const read = %[1]s;
  const sleep = ms => new Promise(r => setTimeout(r, ms));
  const srcOf = i => i.currentSrc || i.src || '';
  const viewer = () => document.querySelector(%[3]s);
  // Closing takes about a second; a second click too early could undo it.
  const closeViewer = async () => {
    for (let t = 0, next = 0; viewer() && t < 5000; t += 100) {
      const close = viewer().querySelector(%[4]s);
      if (close && t >= next) { close.click(); next = t + 2000; }
      await sleep(100);
    }
  };
  const previewOnly = async () => ({ data: await read(src), full: false, viewerOpen: !!viewer() });

  await closeViewer(); // one left open would hide this image and offer another one's original
  const preview = [...document.querySelectorAll(%[2]s)].find(i => srcOf(i) === src);
  if (viewer() || !preview) return previewOnly();
  const open = preview.closest('button');
  if (!open) return { data: await read(src), full: true, viewerOpen: false };

  const width = i => i.getBoundingClientRect().width;
  const drawn = i => i.complete && i.naturalWidth > 0 && width(i) > 0;
  const usable = () => drawn(preview) && !open.disabled;
  for (let t = 0; !usable() && t < waitMs; t += 100) await sleep(100);
  if (!usable()) return previewOnly();
  // The viewer also holds the preview, a blurred copy of it and a strip of
  // small copies. The original is the image that is new to the page and no
  // smaller, in pixels or on screen, than the preview.
  const known = new Set([...document.images].map(srcOf));
  const minShown = width(preview), minPixels = preview.naturalWidth;
  const original = () => [...document.querySelectorAll(%[3]s + ' img')].find(i =>
    srcOf(i).startsWith('blob:') && !known.has(srcOf(i)) && drawn(i) && width(i) >= minShown && i.naturalWidth >= minPixels);
  open.click();
  // The original gets its own full wait, so the viewer has time to appear and
  // can't open after this has returned.
  const end = Date.now() + waitMs;
  let data = null;
  while (data === null && Date.now() < end) {
    const i = original();
    // muse may swap the image while it is read; then look again.
    if (i) data = await read(srcOf(i)).catch(() => null);
    if (data === null) await sleep(100);
  }
  await closeViewer();
  return data === null ? previewOnly() : { data, full: true, viewerOpen: !!viewer() };
}`, toBase64JS, q(selResultImage), q(selViewer), q(selCloseViewer))

// ImageFile is a downloaded result image.
type ImageFile struct {
	Data []byte
	// Full is false when muse did not load the original in time and Data is
	// only the chat's small preview.
	Full bool
	// ViewerOpen means muse's viewer would not close. It covers the chat and
	// has a text box of its own, so the page must not be used again.
	ViewerOpen bool
}

// DownloadImage fetches the original of the result image that the chat shows
// at src, waiting up to wait for muse to load it.
func DownloadImage(ctx context.Context, src string, wait time.Duration) (ImageFile, error) {
	type result struct {
		Data       string `json:"data"`
		Full       bool   `json:"full"`
		ViewerOpen bool   `json:"viewerOpen"`
	}
	js := fmt.Sprintf(`(%s)(%s, %d)`, fullImageJS, q(src), wait.Milliseconds())
	r, err := chromedp.Run(ctx, chromedp.Evaluate[result](js, chromedp.EvalAwaitPromise))
	if err != nil {
		return ImageFile{}, fmt.Errorf("downloading image: %w", err)
	}
	data, err := base64.StdEncoding.DecodeString(r.Data)
	return ImageFile{Data: data, Full: r.Full, ViewerOpen: r.ViewerOpen}, err
}

// Decide clicks Approve or Deny on the approval card.
func Decide(ctx context.Context, approve bool) error {
	labels := denyLabels
	if approve {
		labels = approveLabels
	}
	js := fmt.Sprintf(`(() => {
  const card = %s;
  if (!card) return 'nocard';
  const re = new RegExp(%s, 'i');
  const b = [...card.querySelectorAll('button,[role=button]')].find(b => re.test((b.innerText || '').trim()));
  if (!b || b.disabled) return 'nobutton';
  b.click();
  return 'clicked';
})()`, pendingCardJS, q(labels))
	res, err := chromedp.Run(ctx, chromedp.Evaluate[string](js))
	if err != nil {
		return err
	}
	switch res {
	case "clicked":
		return nil
	case "nocard":
		return fmt.Errorf("no approval card on the page: %w", ErrNoButton)
	default:
		return ErrNoButton
	}
}

// confirmDeleteLabels match the confirm button of the delete dialog (muse's
// says "Delete").
const confirmDeleteLabels = `^(delete|delete chat|confirm|yes)$`

// DeleteOpenChat deletes the chat open in this tab, which must be chat id:
// the open chat's row in the side-chats panel, More thread actions, Delete,
// and the confirmation if muse asks for one. It returns once muse has left
// the chat or dropped its row.
func DeleteOpenChat(ctx context.Context, id string) error {
	st, err := Snapshot(ctx)
	if err != nil {
		return err
	}
	if open, ok := ThreadID(st.URL); !ok || open != id {
		return fmt.Errorf("the tab shows %s, not chat %s; nothing was deleted", st.URL, id)
	}
	if err := waitChatLoaded(ctx); err != nil {
		return err
	}
	row := fmt.Sprintf(`document.querySelector(%s)`, q(selCurrentRow))
	if _, err := centre(ctx, row); err != nil {
		if err := click(ctx, fmt.Sprintf(`document.querySelector(%s)`, q(selChatTitle))); err != nil {
			return fmt.Errorf("opening the side chats: %w", err)
		}
	}
	if _, err := waitCentre(ctx, row, 5*time.Second); err != nil {
		return fmt.Errorf("muse shows no row for the open chat: %w", err)
	}
	// The list moves whenever another chat gets a message, so a click at a
	// position could land on another chat's row or menu. Every step below acts
	// on the open chat's own row, the menu that row's button opened, and only
	// while chat id is still the open one.
	button := fmt.Sprintf(`(location.pathname.includes(%s) ? %s?.querySelector(%s) : null)`, q(id), row, q(selRowMenu))
	// The menu opens on pointerdown, not on click.
	if err := waitTrue(ctx, fmt.Sprintf(`(() => {
  const b = %s;
  if (!b) return false;
  if (b.getAttribute('aria-expanded') !== 'true')
    b.dispatchEvent(new PointerEvent('pointerdown', {bubbles: true, cancelable: true, button: 0, pointerType: 'mouse'}));
  return b.getAttribute('aria-expanded') === 'true';
})()`, button), "opening the chat's menu"); err != nil {
		return err
	}
	if err := waitTrue(ctx, fmt.Sprintf(`(() => {
  const b = %s;
  const menu = b?.getAttribute('aria-expanded') === 'true' && document.getElementById(b.getAttribute('aria-controls') || '');
  const item = menu && [...menu.querySelectorAll('[role=menuitem]')].find(m => m.innerText.trim() === 'Delete');
  if (!item) return false;
  item.click();
  return true;
})()`, button), "Delete in the chat's menu"); err != nil {
		return err
	}
	// Only the dialog that asks about deleting a chat is answered; any other
	// one that happens to be open is left alone.
	confirm := fmt.Sprintf(`(() => {
  if (!location.pathname.includes(%s)) return false;
  const b = [...document.querySelectorAll('[role=alertdialog],[role=dialog]')]
    .filter(d => /^\s*delete (side )?chat\?/i.test(d.innerText))
    .flatMap(d => [...d.querySelectorAll('button')])
    .find(b => new RegExp(%s, 'i').test(b.innerText.trim()) && !b.disabled && b.getClientRects().length > 0);
  if (!b) return false;
  b.click();
  return true;
})()`, q(id), q(confirmDeleteLabels))
	// muse first drops the chat's row, then leaves the chat for its home page.
	// A row that is missing because the panel closed proves nothing.
	left := fmt.Sprintf(`location.pathname === '/' && !!document.querySelector(%s)`, q(selInput))
	rowGone := fmt.Sprintf(`location.pathname.includes(%s) && !!document.querySelector(%s)?.getClientRects().length
  && !document.querySelector(%s) && !document.querySelector('[role=alertdialog],[role=dialog]')`,
		q(id), q(selSidePanel), q(selCurrentRow))
	start, confirmed := time.Now(), false
	for time.Since(start) < 15*time.Second {
		if !confirmed {
			confirmed, _ = chromedp.Run(ctx, chromedp.Evaluate[bool](confirm))
		}
		done := left
		if confirmed {
			done = `(` + left + `) || (` + rowGone + `)`
		}
		// Without a confirmation only the move to the home page counts, and
		// not before a dialog would have shown.
		if confirmed || time.Since(start) > 3*time.Second {
			if ok, err := chromedp.Run(ctx, chromedp.Evaluate[bool](done)); err == nil && ok {
				return nil
			}
		}
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
	if !confirmed {
		return errors.New("muse did not ask to confirm the delete; check the chat in muse.ai")
	}
	return errors.New("muse did not delete the chat; check it in muse.ai")
}

// waitChatLoaded waits until the chat switcher or the open chat's row shows
// and the chat has stopped loading. The composer is ready a few seconds before that.
func waitChatLoaded(ctx context.Context) error {
	js := fmt.Sprintf(`(() => {
  if ([...document.querySelectorAll('button')].some(b => b.innerText.trim() === 'Try again')) return 'error';
  const shown = [...document.querySelectorAll(%s)].some(e => e.getClientRects().length > 0);
  return shown && !document.querySelector(%s) ? 'ok' : 'wait';
})()`, q(selChatTitle+", "+selCurrentRow), q(selChatLoading))
	deadline := time.Now().Add(30 * time.Second)
	for {
		res, err := chromedp.Run(ctx, chromedp.Evaluate[string](js))
		switch {
		case err == nil && res == "ok":
			return nil
		case err == nil && res == "error":
			return ErrChatUnavailable
		case time.Now().After(deadline):
			return errors.New("the muse chat did not finish loading")
		}
		if err := sleep(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
}

// centre scrolls the element el (a JS expression) into view and returns the
// middle of its box.
func centre(ctx context.Context, el string) ([]float64, error) {
	pt, err := chromedp.Run(ctx, chromedp.Evaluate[[]float64](fmt.Sprintf(`(() => {
  const e = %s;
  if (!e) return [];
  e.scrollIntoView({block: 'center'});
  const r = e.getBoundingClientRect();
  return r.width > 0 && r.height > 0 ? [r.x + r.width / 2, r.y + r.height / 2] : [];
})()`, el)))
	if err != nil {
		return nil, err
	}
	if len(pt) != 2 {
		return nil, errors.New("not on the page")
	}
	return pt, nil
}

// click clicks the middle of el with real mouse events. Only for things that stay
// in place: rows in the list of chats move.
func click(ctx context.Context, el string) error {
	pt, err := centre(ctx, el)
	if err != nil {
		return err
	}
	return chromedp.Do(ctx, chromedp.MouseClickXY(pt[0], pt[1]))
}

func waitCentre(ctx context.Context, el string, limit time.Duration) ([]float64, error) {
	deadline := time.Now().Add(limit)
	for {
		pt, err := centre(ctx, el)
		if err == nil || time.Now().After(deadline) {
			return pt, err
		}
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			return nil, err
		}
	}
}

// waitTrue runs js until it returns true, for up to 5 seconds.
func waitTrue(ctx context.Context, js, what string) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		ok, err := chromedp.Run(ctx, chromedp.Evaluate[bool](js))
		if err == nil && ok {
			return nil
		}
		if time.Now().After(deadline) {
			if err == nil {
				err = errors.New("not on the page")
			}
			return fmt.Errorf("%s: %w", what, err)
		}
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
