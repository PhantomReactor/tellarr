package server

import (
	"encoding/xml"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	dbm "tellarr/internal/database/models"
	"tellarr/internal/pkg/torznabcats"
)

func newDownloader() *downloader.Downloader {
	return downloader.NewDownloader().WithPartSize(downloadPartSize)
}

// newznabNS is the legacy Newznab DTD namespace — kept declared on the root
// for any client (or Prowlarr indexer registered as implementation
// "Newznab") that still looks for xmlns:newznab. It is NOT what our <attr>
// elements are bound to, though.
const newznabNS = "http://www.newznab.com/DTD/2010/feeds/attributes/"

// torznabNS is the namespace Prowlarr's TorznabRssParser actually reads
// item <attr> elements from (see NzbDrone.Core.Indexers.Torznab.
// TorznabRssParser.ns in Prowlarr's source) — distinct from, and NOT
// backwards compatible with, the older Newznab DTD URI above. Every item
// attribute (category, size, seeders, magneturl, infohash, ...) is looked
// up by this exact namespace URI, so attrs declared under the wrong one are
// silently invisible to Prowlarr — it doesn't fall back or warn, it just
// finds zero attrs, which is why using newznabNS here manifested as every
// single release being rejected with "No categories provided".
const torznabNS = "http://torznab.com/schemas/2015/feed"

type torznabAttr struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}

type torznabEnclosure struct {
	URL    string `xml:"url,attr"`
	Length int64  `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}

type torznabItem struct {
	Title     string           `xml:"title"`
	GUID      string           `xml:"guid"`
	PubDate   string           `xml:"pubDate"`
	Size      int64            `xml:"size"`
	Enclosure torznabEnclosure `xml:"enclosure"`
	Attrs     []torznabAttr    `xml:"torznab:attr"`
}

type torznabChannel struct {
	Title       string        `xml:"title"`
	Description string        `xml:"description"`
	Link        string        `xml:"link"`
	Items       []torznabItem `xml:"item"`
}

type torznabRSS struct {
	XMLName      xml.Name       `xml:"rss"`
	Version      string         `xml:"version,attr"`
	XmlnsNewznab string         `xml:"xmlns:newznab,attr"`
	XmlnsTorznab string         `xml:"xmlns:torznab,attr"`
	Channel      torznabChannel `xml:"channel"`
}

type torznabError struct {
	XMLName     xml.Name `xml:"error"`
	Code        int      `xml:"code,attr"`
	Description string   `xml:"description,attr"`
}

func (s *Server) RegisterTorznabRoutes(r chi.Router) {
	r.Get("/torznab/{channel}/api", s.HandleTorznab)
	r.Get("/d/{channel}/{messageId}", s.HandleTorrentLink)
	r.Head("/d/{channel}/{messageId}", s.HandleTorrentLink)
}

// validateApiKey checks the apikey query parameter against stored API tokens.
func (s *Server) validateApiKey(r *http.Request) bool {
	apikey := r.URL.Query().Get("apikey")
	if apikey == "" {
		return false
	}
	tokens, err := s.apiTokens()
	if err != nil {
		return false
	}
	for _, t := range tokens {
		if t.Token == apikey {
			return true
		}
	}
	return false
}

func writeTorznabError(w http.ResponseWriter, code int, desc string) {
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(torznabError{Code: code, Description: desc})
}

func (s *Server) HandleTorznab(w http.ResponseWriter, r *http.Request) {
	if !s.validateApiKey(r) {
		writeTorznabError(w, 100, "Incorrect user credentials")
		return
	}

	// chi matches this route on the raw (escaped) path because the segment
	// may itself contain an escaped "/" (channel names can contain slashes),
	// so chi.URLParam hands back the value still percent-encoded — decode it
	// before using it as a lookup key.
	channelName, err := url.PathUnescape(chi.URLParam(r, "channel"))
	if err != nil {
		writeTorznabError(w, 900, "Internal error")
		return
	}
	dialog, err := s.dialogRepo.GetDialogByName(channelName)
	if err != nil {
		writeTorznabError(w, 900, "Internal error")
		return
	}
	if dialog == nil || !dialog.Indexer {
		writeTorznabError(w, 300, "Unknown indexer channel: "+channelName)
		return
	}
	catKeys := torznabcats.ParseKeys(dialog.Categories)

	t := r.URL.Query().Get("t")
	if t == "caps" {
		s.writeCaps(w, catKeys)
		return
	}
	// Standard torznab function names: search, tvsearch, movie
	// ("movieSearch" kept for backwards compatibility).
	t = strings.ToLower(t)
	if t != "search" && t != "tvsearch" && t != "movie" && t != "moviesearch" {
		writeTorznabError(w, 202, "No such function: "+t)
		return
	}

	query := buildTorznabQuery(r)
	results, err := s.searchChannelDialog(dialog, query, 50)
	if err != nil {
		slog.Error("torznab search failed", "channel", channelName, "err", err)
		writeTorznabError(w, 900, "Search failed")
		return
	}

	// Emit parent + subcategory ids for whichever categories this channel
	// was registered under (see torznabcats), so every result carries the
	// same category set the caps endpoint advertises — no more, no less —
	// and survives category-intersection filtering in Sonarr/Radarr/Lidarr/
	// Prowlarr for exactly the query types that channel actually applies to.
	categoryIDs := torznabcats.IDsForKeys(catKeys)
	categories := make([]string, len(categoryIDs))
	for i, id := range categoryIDs {
		categories[i] = strconv.Itoa(id)
	}

	base := s.baseURL()
	items := make([]torznabItem, 0, len(results))
	for _, res := range results {
		hash := SyntheticHash(dialog.DialogId, res.MessageId, res.Name)
		pubDate := time.Now().UTC().Format(time.RFC1123Z)
		item := torznabItem{
			Title:   res.Name,
			GUID:    hash,
			PubDate: pubDate,
			Size:    res.Size,
		}
		attrs := make([]torznabAttr, 0, 2+len(categories))
		for _, c := range categories {
			attrs = append(attrs, torznabAttr{Name: "category", Value: c})
		}
		if res.IsTorrent {
			link := fmt.Sprintf("%s/d/%d/%d", base, dialog.DialogId, res.MessageId)
			item.Enclosure = torznabEnclosure{URL: link + ".torrent", Length: res.Size, Type: "application/x-bittorrent"}
		} else {
			magnet := magnetFor(base, hash, res.Name, res.Size, dialog.DialogId, res.MessageId, res.URL)
			item.Enclosure = torznabEnclosure{URL: magnet, Length: res.Size, Type: "application/x-bittorrent"}
			attrs = append(attrs,
				torznabAttr{Name: "magnetUrl", Value: magnet},
				torznabAttr{Name: "infohash", Value: hash},
			)
		}
		item.Attrs = attrs
		items = append(items, item)
	}

	feed := torznabRSS{
		Version:      "2.0",
		XmlnsNewznab: newznabNS,
		XmlnsTorznab: torznabNS,
		Channel: torznabChannel{
			Title:       "Tellarr[" + channelName + "]",
			Description: "Tellarr Torznab feed for channel " + channelName,
			Link:        base,
			Items:       items,
		},
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(xml.Header))
	_ = xml.NewEncoder(w).Encode(feed)
}

// magnetFor builds the fake magnet *Arr hands to our emulated qBittorrent.
// The original Telegram location travels in the custom x.tellarr parameter;
// for link posts x.tellurl pins the exact aggregator URL the requester picked
// (a message can carry many quality/episode links).
func magnetFor(base, hash, name string, size int64, dialogId, messageId int64, providerURL string) string {
	ref := fmt.Sprintf("%s/d/%d/%d", base, dialogId, messageId)
	var b strings.Builder
	b.WriteString("magnet:?xt=urn:btih:")
	b.WriteString(hash)
	b.WriteString("&dn=")
	b.WriteString(url.QueryEscape(name))
	if size > 0 {
		b.WriteString("&xl=")
		b.WriteString(strconv.FormatInt(size, 10))
	}
	b.WriteString("&x.tellarr=")
	b.WriteString(url.QueryEscape(ref))
	if providerURL != "" {
		b.WriteString("&x.tellurl=")
		b.WriteString(url.QueryEscape(providerURL))
	}
	b.WriteString("&tr=udp://tracker.tellarr.invalid:6969/announce")
	return b.String()
}

// parseTellarrRef extracts the /d/{dialog}/{message} reference from an x.tellarr param.
func parseTellarrRef(ref string) (dialogId, messageId int64, ok bool) {
	idx := strings.LastIndex(ref, "/d/")
	if idx < 0 {
		return 0, 0, false
	}
	parts := strings.Split(strings.TrimPrefix(ref[idx:], "/d/"), "/")
	if len(parts) < 2 {
		return 0, 0, false
	}
	dialogId, err1 := strconv.ParseInt(parts[0], 10, 64)
	messageId, err2 := strconv.ParseInt(parts[1], 10, 64)
	return dialogId, messageId, err1 == nil && err2 == nil
}

// buildTorznabQuery merges q/season/ep into a single search term.
func buildTorznabQuery(r *http.Request) string {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	season := r.URL.Query().Get("season")
	ep := r.URL.Query().Get("ep")
	if season != "" && ep != "" && !strings.Contains(q, "S") {
		sNum, _ := strconv.Atoi(season)
		eNum, _ := strconv.Atoi(ep)
		q = fmt.Sprintf("%s S%02dE%02d", q, sNum, eNum)
	}
	return q
}

// writeCaps renders the Torznab caps response, advertising only the
// categories this channel was actually registered under (catKeys — see
// torznabcats.ParseKeys) so Prowlarr's "Category" column, and any *Arr
// app's category-intersection filtering, reflect what the channel really
// carries instead of a fixed superset.
func (s *Server) writeCaps(w http.ResponseWriter, catKeys []string) {
	var cats strings.Builder
	for _, c := range torznabcats.Selected(catKeys) {
		if len(c.SubCats) == 0 {
			fmt.Fprintf(&cats, "    <category id=\"%d\" name=%q/>\n", c.ID, c.Title)
			continue
		}
		fmt.Fprintf(&cats, "    <category id=\"%d\" name=%q>", c.ID, c.Title)
		for _, sc := range c.SubCats {
			fmt.Fprintf(&cats, "<subcat id=\"%d\" name=%q/>", sc.ID, sc.Title)
		}
		cats.WriteString("</category>\n")
	}

	caps := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<caps>
  <server version="1.0" title="Tellarr"/>
  <limits max="50" default="50"/>
  <registration available="no" open="no"/>
  <searching>
    <search available="yes"/>
    <tv-search available="yes" supportedParams="q,season,ep"/>
    <movie-search available="yes" supportedParams="q"/>
    <music-search available="yes" supportedParams="q"/>
  </searching>
  <categories>
%s  </categories>
</caps>`, cats.String())
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	_, _ = w.Write([]byte(caps))
}

// searchChannelDialog runs a Telegram search against one channel and returns
// enriched media results.
func (s *Server) searchChannelDialog(dialog *dbm.Dialog, query string, limit int) ([]MediaInfoResult, error) {
	msgs, err := s.fetchChannelMessages(dialog, query, limit)
	if err != nil {
		return nil, err
	}
	return enrichChannelMessages(dialog, msgs), nil
}

// fetchChannelMessages returns raw channel messages for a torznab query.
// An empty query falls back to the channel's latest history: Radarr's
// indexer test and every *Arr's RSS sync query without a q term, and
// Telegram's messages.search matches nothing without a term, which made
// those requests return an empty feed (Radarr: "Query successful, but no
// results in the configured categories").
func (s *Server) fetchChannelMessages(dialog *dbm.Dialog, query string, limit int) ([]tg.MessageClass, error) {
	t, err := s.getTelegramClient(dialog.SessionId)
	if err != nil {
		return nil, err
	}
	api := t.client.API()
	if limit <= 0 {
		limit = 50
	}
	peer := &tg.InputPeerChannel{
		ChannelID:  dialog.DialogId,
		AccessHash: dialog.AccessHash,
	}
	if strings.TrimSpace(query) == "" {
		res, err := api.MessagesGetHistory(t.context, &tg.MessagesGetHistoryRequest{
			Peer:  peer,
			Limit: limit,
		})
		if err != nil {
			return nil, err
		}
		m, ok := res.(*tg.MessagesChannelMessages)
		if !ok {
			return nil, fmt.Errorf("unexpected history response type")
		}
		return m.Messages, nil
	}
	res, err := api.MessagesSearch(t.context, &tg.MessagesSearchRequest{
		Peer:   peer,
		Q:      query,
		Limit:  limit,
		Filter: &tg.InputMessagesFilterEmpty{},
	})
	if err != nil {
		return nil, err
	}
	m, ok := res.(*tg.MessagesChannelMessages)
	if !ok {
		return nil, fmt.Errorf("unexpected search response type")
	}
	return m.Messages, nil
}

// enrichChannelMessages turns raw channel messages into indexable release
// results: documents become file entries, link-only posts expand into one
// result per aggregator link so the requester can pick a specific
// quality/episode (x.tellurl in each magnet pins the exact link).
func enrichChannelMessages(dialog *dbm.Dialog, msgs []tg.MessageClass) []MediaInfoResult {
	var out []MediaInfoResult
	for _, m := range msgs {
		msg, ok := m.(*tg.Message)
		if !ok {
			continue
		}
		var doc *tg.Document
		if md, isMMD := msg.Media.(*tg.MessageMediaDocument); msg.Media != nil && isMMD {
			doc, _ = md.Document.AsNotEmpty()
		}
		if doc == nil {
			for _, ref := range providerLinksInMessage(msg) {
				out = append(out, MediaInfoResult{
					Name:      ref.Title,
					Size:      guessSize(msg, ref.Title),
					MessageId: int64(msg.ID),
					IsTorrent: false,
					URL:       ref.URL,
				})
			}
			continue
		}
		filename := documentFilename(doc, "")
		isMedia, isTorrent := isIndexableMedia(doc, filename)
		if !isMedia && !isTorrent {
			continue
		}
		if filename == "" {
			filename = fmt.Sprintf("%d_%d", dialog.DialogId, msg.ID)
		}
		out = append(out, MediaInfoResult{
			Name:      filename,
			Size:      doc.Size,
			MessageId: int64(msg.ID),
			IsTorrent: isTorrent,
		})
	}
	return out
}

// audioExtensions are common (often lossless) audio rip formats. Telegram
// frequently uploads these under a generic MIME type (e.g.
// application/octet-stream) with no DocumentAttributeAudio, so the filename
// extension is checked as a fallback alongside MIME/attribute detection.
var audioExtensions = []string{".flac", ".wav", ".ape", ".wv", ".alac", ".dsf", ".mp3", ".m4a", ".aac", ".ogg", ".opus"}

// isIndexableMedia reports whether doc is content Tellarr can surface as a
// search/browse result: video, audio, or a raw .torrent file.
func isIndexableMedia(doc *tg.Document, filename string) (isMedia, isTorrent bool) {
	isTorrent = strings.EqualFold(doc.MimeType, "application/x-bittorrent") ||
		strings.HasSuffix(strings.ToLower(filename), ".torrent")
	isVideo := strings.HasPrefix(doc.MimeType, "video/")
	isAudio := strings.HasPrefix(doc.MimeType, "audio/")
	for _, attr := range doc.Attributes {
		switch attr.(type) {
		case *tg.DocumentAttributeVideo:
			isVideo = true
		case *tg.DocumentAttributeAudio:
			isAudio = true
		}
	}
	if !isAudio {
		lower := strings.ToLower(filename)
		for _, ext := range audioExtensions {
			if strings.HasSuffix(lower, ext) {
				isAudio = true
				break
			}
		}
	}
	return isVideo || isAudio, isTorrent
}

// MediaInfoResult is the internal enriched search result.
type MediaInfoResult struct {
	Name      string
	Size      int64
	MessageId int64
	IsTorrent bool
	// URL is the exact aggregator link for link-post results ("" for media).
	URL string
}

// canAccessLinks allows apikey holders and logged-in UI users.
func (s *Server) canAccessLinks(r *http.Request) bool {
	if s.validateApiKey(r) {
		return true
	}
	c, err := r.Cookie(sessionCookie)
	return err == nil && c.Value != ""
}

// HandleTorrentLink streams a genuine .torrent file out of a Telegram message.
func (s *Server) HandleTorrentLink(w http.ResponseWriter, r *http.Request) {
	if !s.canAccessLinks(r) {
		writeTorznabError(w, 100, "Incorrect user credentials")
		return
	}
	channelId, err := strconv.ParseInt(chi.URLParam(r, "channel"), 10, 64)
	if err != nil {
		http.Error(w, "bad channel id", http.StatusBadRequest)
		return
	}
	messageId, err := strconv.ParseInt(chi.URLParam(r, "messageId"), 10, 64)
	if err != nil {
		http.Error(w, "bad message id", http.StatusBadRequest)
		return
	}
	dialog, err := s.dialogRepo.GetDialogsByDialogId(channelId)
	if err != nil || dialog == nil {
		http.Error(w, "channel not found", http.StatusNotFound)
		return
	}
	t, err := s.getTelegramClient(dialog.SessionId)
	if err != nil {
		http.Error(w, "telegram session unavailable", http.StatusServiceUnavailable)
		return
	}
	doc, err := s.fetchDocument(t, channelId, messageId)
	if err != nil {
		http.Error(w, "media not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/x-bittorrent")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"tellarr_%d_%d.torrent\"", channelId, messageId))
	w.WriteHeader(http.StatusOK)
	api, err := t.downloadAPI(t.context, doc.DCID)
	if err != nil {
		slog.Error("download pool unavailable", "err", err)
		return
	}
	dl := newDownloader()
	_, err = dl.Download(api, &tg.InputDocumentFileLocation{
		ID:            doc.ID,
		AccessHash:    doc.AccessHash,
		FileReference: doc.FileReference,
	}).Stream(r.Context(), w)
	if err != nil {
		slog.Error("torrent link stream failed", "err", err)
	}
}
