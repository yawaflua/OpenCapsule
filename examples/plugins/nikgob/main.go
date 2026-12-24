// Copyright 2026 The Marusya-Gemini Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Command nikgob is a two-sided plugin for authorizing the music.nikgob
// headless agent (nikgobd) running on a speaker into the user's home Mesh
// ("Межсеть") and issuing local API tokens.
//
// The speaker half watches nikgobd's data directory (mesh/pair-code,
// mesh/ring.json and nikgobd.lock), reports pairing state to the server half,
// and executes `nikgobd pair <ticket>` and `nikgobd token ...` on request.
// The server half exposes voice tools (nikgob_status, nikgob_pair) and a web
// panel page at /plugins/nikgob/ where the user can read the 6-digit pairing
// code, paste an invite ticket, or create an API token.
//
// Build both halves from the repository root:
//
//	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o examples/plugins/nikgob/nikgob-agent ./examples/plugins/nikgob
//	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o examples/plugins/nikgob/nikgob-server ./examples/plugins/nikgob
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/yawaflua/marusya-gemini/pkg/pluginsdk"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	p := pluginsdk.New()
	if os.Getenv("MARUSYA_PLUGIN_HOST") == pluginsdk.HostAgent {
		setupSpeaker(ctx, p, execRunner{})
	} else {
		setupServer(ctx, p, execRunner{})
	}
	if err := p.Serve(ctx, os.Stdin, os.Stdout); err != nil {
		log.Fatal(err)
	}
}

func setupSpeaker(runCtx context.Context, p *pluginsdk.Plugin, runner Runner) {
	var (
		cfgMu     sync.RWMutex
		cfg       = Config{PollSeconds: 3}
		pluginDir string
		dataDir   string
		lastMu    sync.Mutex
		lastSt    Status
		hasLast   bool
	)

	getConfig := func() (Config, string, string) {
		cfgMu.RLock()
		defer cfgMu.RUnlock()
		return cfg, pluginDir, dataDir
	}

	publishStatus := func(ctx context.Context, force bool) Status {
		c, pdir, dir := getConfig()
		st := ReadStatus(dir)
		bin := ResolveBin(c, pdir, os.Getenv)
		st.Installed = bin != ""
		st.BinPath = bin
		lastMu.Lock()
		changed := !hasLast || !lastSt.Equal(st)
		wasPaired := hasLast && lastSt.Paired
		lastSt = st
		hasLast = true
		lastMu.Unlock()

		if force || changed {
			if err := p.Send(ctx, "", WireMessage{Kind: "status", Status: &st}); err != nil {
				p.Log("warn", "send status: %v", err)
			}
			if !wasPaired && st.Paired {
				if _, err := p.Command(ctx, "", "ring.set", map[string]any{
					"scene": "solid", "color": "33cc66", "brightness": 35, "seconds": 4,
				}); err != nil {
					p.Log("debug", "ring feedback: %v", err)
				}
			}
		}
		return st
	}

	p.OnInit(func(_ context.Context, in pluginsdk.Init) error {
		c := Config{PollSeconds: 3}
		if err := p.Config(&c); err != nil {
			return fmt.Errorf("config: %w", err)
		}
		if c.PollSeconds < 1 {
			c.PollSeconds = 3
		}
		dir := ResolveDataDir(c, os.Getenv)
		cfgMu.Lock()
		cfg = c
		pluginDir = in.PluginDir
		dataDir = dir
		cfgMu.Unlock()

		p.Log("info", "nikgob agent watching %s", dir)
		go func() {
			publishStatus(runCtx, true)
			ticker := time.NewTicker(time.Duration(c.PollSeconds) * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-runCtx.Done():
					return
				case <-ticker.C:
					publishStatus(runCtx, false)
				}
			}
		}()
		return nil
	})

	p.OnEvent(func(ctx context.Context, e pluginsdk.Event) {
		if e.Kind != pluginsdk.EventState {
			return
		}
		state, _ := e.Data["state"].(string)
		if state == "" {
			return
		}
		if err := p.Send(ctx, "", WireMessage{Kind: "speaker_state", State: state}); err != nil {
			p.Log("debug", "send speaker_state: %v", err)
		}
	}, pluginsdk.EventState)

	p.OnMessage(func(ctx context.Context, m pluginsdk.Message) {
		var req WireMessage
		if err := json.Unmarshal(m.Data, &req); err != nil || req.Kind != "request" {
			return
		}
		go func() {
			c, pdir, _ := getConfig()
			if bin := ResolveBin(c, pdir, os.Getenv); bin != "" {
				c.Nikgobd = bin
			}
			reply := WireMessage{Kind: "reply", ID: req.ID, Action: req.Action}
			switch req.Action {
			case "refresh":
				st := publishStatus(runCtx, false)
				reply.OK = true
				reply.Status = &st
			case "pair":
				pairCtx, cancel := context.WithTimeout(runCtx, 50*time.Second)
				msg, err := PairWithTicket(pairCtx, runner, c, req.Ticket)
				cancel()
				st := publishStatus(runCtx, true)
				reply.Status = &st
				if err != nil {
					reply.Error = err.Error()
				} else {
					reply.OK = true
					reply.Message = msg
				}
			case "token":
				tokCtx, cancel := context.WithTimeout(runCtx, 15*time.Second)
				secret, err := CreateAPIToken(tokCtx, runner, c, req.Name, req.Preset, req.Actor)
				cancel()
				st := publishStatus(runCtx, false)
				reply.Status = &st
				if err != nil {
					reply.Error = err.Error()
				} else {
					reply.OK = true
					reply.Token = secret
				}
			default:
				reply.Error = fmt.Sprintf("неизвестное действие %q", req.Action)
			}
			sendCtx, cancel := context.WithTimeout(runCtx, 5*time.Second)
			defer cancel()
			if err := p.Send(sendCtx, "", reply); err != nil {
				p.Log("warn", "send reply %s: %v", req.Action, err)
			}
		}()
	})
}

type pendingCall struct {
	device string
	ch     chan WireMessage
}

type serverHub struct {
	p       *pluginsdk.Plugin
	runCtx  context.Context
	local   *localManager
	bridge  *audioBridge
	mu      sync.Mutex
	status  map[string]Status
	pending map[string]pendingCall
	seq     atomic.Uint64
}

func setupServer(runCtx context.Context, p *pluginsdk.Plugin, runner Runner) *serverHub {
	local := newLocalManager(runCtx, runner, p.Log)
	h := &serverHub{
		p:       p,
		runCtx:  runCtx,
		local:   local,
		bridge:  newAudioBridge(local, p, p.Log),
		status:  map[string]Status{},
		pending: map[string]pendingCall{},
	}

	p.OnInit(func(_ context.Context, in pluginsdk.Init) error {
		var c Config
		if err := p.Config(&c); err != nil {
			return fmt.Errorf("config: %w", err)
		}
		h.local.Configure(in.PluginDir, in.DataDir, c)
		_, _, _, dataDir := h.local.BridgeInfo()
		h.bridge.LoadTarget(c.TargetDevice, dataDir)
		go h.bridge.Run(runCtx)
		return nil
	})

	p.OnMessage(func(_ context.Context, m pluginsdk.Message) {
		var msg WireMessage
		if err := json.Unmarshal(m.Data, &msg); err != nil {
			return
		}
		switch msg.Kind {
		case "status":
			if msg.Status != nil {
				h.setStatus(m.Device, *msg.Status)
			}
		case "reply":
			if msg.Status != nil {
				h.setStatus(m.Device, *msg.Status)
			}
			h.resolve(msg.ID, msg)
		case "speaker_state":
			go h.bridge.OnSpeakerState(runCtx, m.Device, msg.State)
		}
	})

	p.OnEvent(func(_ context.Context, e pluginsdk.Event) {
		switch e.Kind {
		case pluginsdk.EventConnect:
			go func(device string) {
				ctx, cancel := context.WithTimeout(runCtx, 5*time.Second)
				defer cancel()
				_, _ = h.callAgent(ctx, device, WireMessage{Action: "refresh"})
			}(e.Device)
		case pluginsdk.EventDisconnect:
			h.dropDevice(e.Device)
		}
	}, pluginsdk.EventConnect, pluginsdk.EventDisconnect)

	p.Tool(pluginsdk.ToolSpec{
		Name: "nikgob_status",
		Description: "Returns the music.nikgob (nikgobd) authorization and Mesh pairing status for speakers, " +
			"including the 6-digit pairing code when a speaker is unpaired. Use it when the user asks for the " +
			"music.nikgob pairing code or whether the speaker is linked to music.nikgob.",
		Params: []pluginsdk.Param{{
			Name:        "device",
			Type:        "string",
			Description: "Speaker ID to inspect; omit to check the current speaker and list all speakers.",
		}},
	}, func(ctx context.Context, c pluginsdk.Call) (any, error) {
		target := strings.TrimSpace(c.String("device"))
		if target == "" {
			target = c.Device.ID
		}
		if target != "" {
			refCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			_, _ = h.callAgent(refCtx, target, WireMessage{Action: "refresh"})
			cancel()
		}
		return map[string]any{
			"asked_from": c.Device.ID,
			"server":     h.local.Status(),
			"speakers":   h.snapshot(),
		}, nil
	})

	p.Tool(pluginsdk.ToolSpec{
		Name: "nikgob_pair",
		Description: "Pairs and authorizes the music.nikgob agent (nikgobd) using an invite ticket " +
			"(nkm1...) from \"Add device\" in music.nikgob. Pairs the server's nikgobd by default, or a specific speaker if device is provided.",
		Params: []pluginsdk.Param{
			{
				Name:        "ticket",
				Type:        "string",
				Description: "Invite ticket (nkm1...) or full `nikgobd pair ...` command.",
				Required:    true,
			},
			{
				Name:        "device",
				Type:        "string",
				Description: "Target host: \"server\" (default) or a speaker ID.",
			},
		},
	}, func(ctx context.Context, c pluginsdk.Call) (any, error) {
		target := strings.TrimSpace(c.String("device"))
		if target == "" || target == "server" {
			pairCtx, cancel := context.WithTimeout(ctx, 55*time.Second)
			defer cancel()
			msg, err := h.local.Pair(pairCtx, c.String("ticket"))
			if err != nil {
				return nil, err
			}
			return map[string]any{"device": "server", "message": msg, "status": h.local.Status()}, nil
		}
		pairCtx, cancel := context.WithTimeout(ctx, 55*time.Second)
		defer cancel()
		reply, err := h.callAgent(pairCtx, target, WireMessage{
			Action: "pair",
			Ticket: c.String("ticket"),
		})
		if err != nil {
			return nil, err
		}
		if !reply.OK {
			return nil, errors.New(reply.Error)
		}
		return map[string]any{
			"device":  target,
			"message": reply.Message,
			"status":  reply.Status,
		}, nil
	})

	p.HTTP(h.httpHandler(), false)
	p.Page(pluginsdk.PageSpec{Name: "auth", Title: "music.nikgob"}, pluginsdk.PageHandler{
		Render: func(ctx context.Context) ([]pluginsdk.UINode, error) {
			return h.renderUIPage(ctx, "", ""), nil
		},
		Action: func(ctx context.Context, a pluginsdk.PageActionParams) (pluginsdk.PageActionResult, error) {
			return h.handleUIAction(ctx, a), nil
		},
	})
	return h
}

func (h *serverHub) renderUIPage(ctx context.Context, tokenTarget, issuedToken string) []pluginsdk.UINode {
	srvSt := h.local.Status()
	speakers := h.listSpeakers(ctx)
	nodes := []pluginsdk.UINode{
		h.renderServerCard(srvSt, speakers, tokenTarget == "server", issuedToken),
	}
	for _, sp := range speakers {
		if sp.Status == nil || !sp.Status.Installed {
			continue
		}
		nodes = append(nodes, h.renderSpeakerCard(sp, tokenTarget == sp.Device, issuedToken))
	}
	return nodes
}

func (h *serverHub) renderServerCard(st Status, speakers []speakerView, showToken bool, issuedToken string) pluginsdk.UINode {
	var kids []pluginsdk.UINode
	kids = append(kids, pluginsdk.UIMuted("Демон music.nikgob (nikgobd) на сервере Маруси: автоматическая установка с GitHub Releases, запуск и привязка в Межсеть прямо из панели."))

	if !st.Installed {
		kids = append(kids,
			pluginsdk.UIRow(
				pluginsdk.UIBadge("Не установлен", "warn"),
				pluginsdk.UIButton("Установить nikgobd с GitHub", "install_local", pluginsdk.UIPrimary()),
			),
		)
		if st.LastError != "" {
			kids = append(kids, pluginsdk.UIAlert(st.LastError, "error"))
		}
		return pluginsdk.UICard("music.nikgob (сервер)", kids...)
	}

	var statusBadge pluginsdk.UINode
	switch {
	case st.Paired:
		statusBadge = pluginsdk.UIBadge("Подключено к Межсети", "ok")
	case st.PairCode != "":
		statusBadge = pluginsdk.UIBadge("Ожидает привязки", "warn")
	case st.Running:
		statusBadge = pluginsdk.UIBadge("Запущен (не привязан)", "info")
	default:
		statusBadge = pluginsdk.UIBadge("Остановлен", "")
	}

	var toggleBtn pluginsdk.UINode
	if st.Running {
		toggleBtn = pluginsdk.UIButton("Остановить", "stop_local", pluginsdk.UIOutlined(), pluginsdk.UISmall())
	} else {
		toggleBtn = pluginsdk.UIButton("Запустить", "start_local", pluginsdk.UIPrimary(), pluginsdk.UISmall())
	}

	kids = append(kids,
		pluginsdk.UIRow(
			statusBadge,
			toggleBtn,
			pluginsdk.UIButton("Обновить", "refresh_all", pluginsdk.UIOutlined(), pluginsdk.UISmall()),
			pluginsdk.UIButton("Обновить nikgobd", "install_local", pluginsdk.UITonal(), pluginsdk.UISmall()),
		),
	)
	if st.LastError != "" {
		kids = append(kids, pluginsdk.UIAlert(st.LastError, "error"))
	}

	if st.Paired {
		daemonState := "остановлен"
		if st.Running {
			daemonState = "запущен"
		}
		kids = append(kids,
			pluginsdk.UIKV("Устройство:", st.Name),
			pluginsdk.UIKV("Роль:", st.Scope),
			pluginsdk.UIKV("Демон nikgobd:", daemonState),
		)
		if len(st.Members) > 0 {
			var chips []string
			for _, m := range st.Members {
				label := m.Name
				if label == "" && len(m.Node) >= 8 {
					label = m.Node[:8]
				}
				if m.Kind != "" {
					label += " (" + m.Kind + ")"
				}
				chips = append(chips, label)
			}
			kids = append(kids, pluginsdk.UIChips(chips...))
		}
	} else if st.PairCode != "" {
		code := st.PairCode
		if len(code) == 6 {
			code = code[:3] + " " + code[3:]
		}
		kids = append(kids, pluginsdk.UICode("Введите этот код в music.nikgob → Настройки → Межсеть → Подключить", code, true))
	} else {
		kids = append(kids, pluginsdk.UIMuted("Каталог данных: "+st.DataDir+". Запустите nikgobd, чтобы получить 6-значный код, или вставьте тикет приглашения ниже."))
	}

	if showToken && issuedToken != "" {
		kids = append(kids, pluginsdk.UICode("Выпущенный API-токен (показывается один раз)", issuedToken, true))
	}

	// Audio bridge status and speaker selector.
	br := h.bridge.Snapshot()
	opts := []pluginsdk.UIOption{{Value: "", Label: "Авто (единственная подключённая колонка)"}}
	for _, sp := range speakers {
		opts = append(opts, pluginsdk.UIOption{Value: sp.Device, Label: sp.Device})
	}
	bridgeStatus := "ожидает запуска nikgobd"
	if br.Connected {
		bridgeStatus = "подключён (" + br.StreamBase + ")"
	}
	kids = append(kids, pluginsdk.UIDivider(), pluginsdk.UIHeading("Вывод звука на колонку"))
	kids = append(kids, pluginsdk.UIKV("Аудио-мост:", bridgeStatus))
	if br.Current.Track != nil && br.Current.Track.Title != "" {
		artist := strings.Join(br.Current.Track.Artists, ", ")
		label := br.Current.Track.Title
		if artist != "" {
			label = artist + " — " + label
		}
		kids = append(kids, pluginsdk.UIKV("Сейчас в nikgobd:", label+" ("+br.Current.Status+")"))
	}
	if br.LastError != "" {
		kids = append(kids, pluginsdk.UIAlert("Аудио-мост: "+br.LastError, "error"))
	}
	kids = append(kids, pluginsdk.UIForm("set_target", "Сохранить колонку",
		pluginsdk.UISelect("target_device", "Колонка для воспроизведения", br.TargetDevice, opts...),
	))

	pairForm := pluginsdk.UIForm("pair_local", "Привязать по тикету",
		pluginsdk.UIInput("ticket", "Тикет приглашения", "nkm1... или команда nikgobd pair ...", ""),
	)
	tokForm := pluginsdk.UIForm("token_local", "Создать токен",
		pluginsdk.UIInput("name", "Имя токена", "Маруся", "Маруся"),
		pluginsdk.UIGrid(2,
			pluginsdk.UISelect("preset", "Права", "control",
				pluginsdk.UIOption{Value: "control", Label: "control (управление)"},
				pluginsdk.UIOption{Value: "full", Label: "full (полный)"},
				pluginsdk.UIOption{Value: "read", Label: "read (чтение)"},
			),
			pluginsdk.UISelect("actor", "Роль", "assistant",
				pluginsdk.UIOption{Value: "assistant", Label: "assistant"},
				pluginsdk.UIOption{Value: "agent", Label: "agent"},
				pluginsdk.UIOption{Value: "owner", Label: "owner"},
				pluginsdk.UIOption{Value: "guest", Label: "guest"},
			),
		),
	)

	kids = append(kids,
		pluginsdk.UIDivider(),
		pairForm,
		pluginsdk.UIDetails("Выпустить API-токен", tokForm),
	)
	return pluginsdk.UICard("music.nikgob (сервер)", kids...)
}

func (h *serverHub) renderSpeakerCard(sp speakerView, showToken bool, issuedToken string) pluginsdk.UINode {
	st := sp.Status
	var kids []pluginsdk.UINode
	if st.Paired {
		daemonState := "остановлен"
		if st.Running {
			daemonState = "запущен"
		}
		kids = append(kids,
			pluginsdk.UIRow(
				pluginsdk.UIBadge("Подключено к Межсети", "ok"),
				pluginsdk.UIButton("Обновить", "refresh", pluginsdk.UIOutlined(), pluginsdk.UISmall(), pluginsdk.UIValues(map[string]any{"device": sp.Device})),
			),
			pluginsdk.UIKV("Устройство:", st.Name),
			pluginsdk.UIKV("Роль:", st.Scope),
			pluginsdk.UIKV("Демон nikgobd:", daemonState),
		)
	} else if st.PairCode != "" {
		code := st.PairCode
		if len(code) == 6 {
			code = code[:3] + " " + code[3:]
		}
		kids = append(kids,
			pluginsdk.UIRow(
				pluginsdk.UIBadge("Ожидает привязки", "warn"),
				pluginsdk.UIButton("Обновить", "refresh", pluginsdk.UIOutlined(), pluginsdk.UISmall(), pluginsdk.UIValues(map[string]any{"device": sp.Device})),
			),
			pluginsdk.UICode("Введите этот код в music.nikgob → Настройки → Межсеть → Подключить", code, true),
		)
	} else {
		kids = append(kids,
			pluginsdk.UIRow(
				pluginsdk.UIBadge("nikgobd не запущен", ""),
				pluginsdk.UIButton("Обновить", "refresh", pluginsdk.UIOutlined(), pluginsdk.UISmall(), pluginsdk.UIValues(map[string]any{"device": sp.Device})),
			),
			pluginsdk.UIMuted("Каталог данных: "+st.DataDir),
		)
	}
	if showToken && issuedToken != "" {
		kids = append(kids, pluginsdk.UICode("Выпущенный API-токен (показывается один раз)", issuedToken, true))
	}
	pairForm := pluginsdk.UIForm("pair", "Привязать по тикету",
		pluginsdk.UIInput("ticket", "Тикет приглашения", "nkm1... или команда nikgobd pair ...", ""),
	)
	pairForm.Values = map[string]any{"device": sp.Device}
	kids = append(kids, pluginsdk.UIDivider(), pairForm)
	return pluginsdk.UICard("Колонка "+sp.Device, kids...)
}

func (h *serverHub) handleUIAction(ctx context.Context, a pluginsdk.PageActionParams) pluginsdk.PageActionResult {
	switch a.Action {
	case "install_local":
		ictx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		msg, err := h.local.Install(ictx)
		if err != nil {
			return pluginsdk.PageActionResult{Error: err.Error(), Nodes: h.renderUIPage(ctx, "", "")}
		}
		return pluginsdk.PageActionResult{Nodes: h.renderUIPage(ctx, "", ""), Toast: msg}
	case "start_local":
		if err := h.local.Start(); err != nil {
			return pluginsdk.PageActionResult{Error: err.Error(), Nodes: h.renderUIPage(ctx, "", "")}
		}
		return pluginsdk.PageActionResult{Nodes: h.renderUIPage(ctx, "", ""), Toast: "nikgobd запущен"}
	case "stop_local":
		h.local.Stop()
		return pluginsdk.PageActionResult{Nodes: h.renderUIPage(ctx, "", ""), Toast: "nikgobd остановлен"}
	case "set_target":
		h.bridge.SetTargetDevice(a.String("target_device"))
		return pluginsdk.PageActionResult{Nodes: h.renderUIPage(ctx, "", ""), Toast: "Колонка для вывода звука сохранена"}
	case "pair_local":
		ticket := a.String("ticket")
		if _, err := ExtractTicket(ticket); err != nil {
			return pluginsdk.PageActionResult{Error: err.Error()}
		}
		pctx, cancel := context.WithTimeout(ctx, 55*time.Second)
		defer cancel()
		msg, err := h.local.Pair(pctx, ticket)
		if err != nil {
			return pluginsdk.PageActionResult{Error: err.Error(), Nodes: h.renderUIPage(ctx, "", "")}
		}
		return pluginsdk.PageActionResult{Nodes: h.renderUIPage(ctx, "", ""), Toast: msg}
	case "token_local":
		name := a.String("name")
		if strings.TrimSpace(name) == "" {
			return pluginsdk.PageActionResult{Error: "Укажите имя токена"}
		}
		tctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		tok, err := h.local.CreateToken(tctx, name, a.String("preset"), a.String("actor"))
		if err != nil {
			return pluginsdk.PageActionResult{Error: err.Error(), Nodes: h.renderUIPage(ctx, "", "")}
		}
		return pluginsdk.PageActionResult{Nodes: h.renderUIPage(ctx, "server", tok), Toast: "API-токен выпущен"}
	case "refresh_all":
		for _, sp := range h.listSpeakers(ctx) {
			rctx, cancel := context.WithTimeout(ctx, 4*time.Second)
			_, _ = h.callAgent(rctx, sp.Device, WireMessage{Action: "refresh"})
			cancel()
		}
		return pluginsdk.PageActionResult{Nodes: h.renderUIPage(ctx, "", ""), Toast: "Статус обновлён"}
	case "refresh":
		device := a.String("device")
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if _, err := h.callAgent(rctx, device, WireMessage{Action: "refresh"}); err != nil {
			return pluginsdk.PageActionResult{Error: err.Error(), Nodes: h.renderUIPage(ctx, "", "")}
		}
		return pluginsdk.PageActionResult{Nodes: h.renderUIPage(ctx, "", ""), Toast: "Статус обновлён"}
	case "pair":
		device := a.String("device")
		ticket := a.String("ticket")
		if _, err := ExtractTicket(ticket); err != nil {
			return pluginsdk.PageActionResult{Error: err.Error()}
		}
		pctx, cancel := context.WithTimeout(ctx, 55*time.Second)
		defer cancel()
		reply, err := h.callAgent(pctx, device, WireMessage{Action: "pair", Ticket: ticket})
		if err != nil {
			return pluginsdk.PageActionResult{Error: err.Error()}
		}
		if !reply.OK {
			return pluginsdk.PageActionResult{Error: reply.Error, Nodes: h.renderUIPage(ctx, "", "")}
		}
		return pluginsdk.PageActionResult{Nodes: h.renderUIPage(ctx, "", ""), Toast: reply.Message}
	case "token":
		device := a.String("device")
		name := a.String("name")
		if strings.TrimSpace(name) == "" {
			return pluginsdk.PageActionResult{Error: "Укажите имя токена"}
		}
		tctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		reply, err := h.callAgent(tctx, device, WireMessage{
			Action: "token",
			Name:   name,
			Preset: a.String("preset"),
			Actor:  a.String("actor"),
		})
		if err != nil {
			return pluginsdk.PageActionResult{Error: err.Error()}
		}
		if !reply.OK {
			return pluginsdk.PageActionResult{Error: reply.Error, Nodes: h.renderUIPage(ctx, "", "")}
		}
		return pluginsdk.PageActionResult{Nodes: h.renderUIPage(ctx, device, reply.Token), Toast: "API-токен выпущен"}
	default:
		return pluginsdk.PageActionResult{Error: "Неизвестное действие"}
	}
}

func (h *serverHub) setStatus(device string, st Status) {
	h.mu.Lock()
	h.status[device] = st
	h.mu.Unlock()
}

func (h *serverHub) snapshot() map[string]Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]Status, len(h.status))
	for k, v := range h.status {
		out[k] = v
	}
	return out
}

func (h *serverHub) dropDevice(device string) {
	h.mu.Lock()
	delete(h.status, device)
	var failed []chan WireMessage
	for id, pc := range h.pending {
		if pc.device == device {
			failed = append(failed, pc.ch)
			delete(h.pending, id)
		}
	}
	h.mu.Unlock()
	for _, ch := range failed {
		ch <- WireMessage{Kind: "reply", OK: false, Error: "колонка отключилась"}
	}
}

func (h *serverHub) resolve(id string, reply WireMessage) {
	h.mu.Lock()
	pc, ok := h.pending[id]
	if ok {
		delete(h.pending, id)
	}
	h.mu.Unlock()
	if ok {
		pc.ch <- reply
	}
}

func (h *serverHub) callAgent(ctx context.Context, device string, req WireMessage) (WireMessage, error) {
	id := strconv.FormatUint(h.seq.Add(1), 10)
	req.Kind = "request"
	req.ID = id
	ch := make(chan WireMessage, 1)

	h.mu.Lock()
	h.pending[id] = pendingCall{device: device, ch: ch}
	h.mu.Unlock()

	cleanup := func() {
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
	}

	if err := h.p.Send(ctx, device, req); err != nil {
		cleanup()
		return WireMessage{}, fmt.Errorf("не удалось отправить запрос колонке %s: %w", device, err)
	}

	select {
	case reply := <-ch:
		return reply, nil
	case <-ctx.Done():
		cleanup()
		return WireMessage{}, errors.New("колонка не ответила вовремя (убедитесь, что плагин nikgob включён на колонке)")
	}
}

func (h *serverHub) pickDevice(ctx context.Context, explicit, fallback string) (string, error) {
	if d := strings.TrimSpace(explicit); d != "" {
		return d, nil
	}
	if d := strings.TrimSpace(fallback); d != "" {
		return d, nil
	}
	devs, err := h.p.Devices(ctx)
	if err == nil && len(devs) == 1 {
		return devs[0].ID, nil
	}
	snap := h.snapshot()
	if len(snap) == 1 {
		for id := range snap {
			return id, nil
		}
	}
	return "", errors.New("укажите колонку (device)")
}

type speakerView struct {
	Device string  `json:"device"`
	Online bool    `json:"online"`
	Status *Status `json:"status,omitempty"`
}

func (h *serverHub) listSpeakers(ctx context.Context) []speakerView {
	snap := h.snapshot()
	online := map[string]bool{}
	if devs, err := h.p.Devices(ctx); err == nil {
		for _, d := range devs {
			if d.ID != "" {
				online[d.ID] = true
			}
		}
	}
	ids := map[string]bool{}
	for id := range online {
		ids[id] = true
	}
	for id := range snap {
		ids[id] = true
	}
	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.Strings(sorted)

	out := make([]speakerView, 0, len(sorted))
	for _, id := range sorted {
		v := speakerView{Device: id, Online: online[id]}
		if st, ok := snap[id]; ok {
			cp := st
			v.Status = &cp
		}
		out = append(out, v)
	}
	return out
}

func (h *serverHub) httpHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "Метод не поддерживается", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(panelHTML))
	})

	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "Метод не поддерживается")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"devices": h.listSpeakers(r.Context())})
	})

	mux.HandleFunc("/refresh", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "Метод не поддерживается")
			return
		}
		var body struct {
			Device string `json:"device"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "Некорректный JSON")
			return
		}
		device, err := h.pickDevice(r.Context(), body.Device, "")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		reply, err := h.callAgent(ctx, device, WireMessage{Action: "refresh"})
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, err.Error())
			return
		}
		if !reply.OK {
			writeJSONError(w, http.StatusBadRequest, reply.Error)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "device": device, "status": reply.Status})
	})

	mux.HandleFunc("/pair", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "Метод не поддерживается")
			return
		}
		var body struct {
			Device string `json:"device"`
			Ticket string `json:"ticket"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "Некорректный JSON")
			return
		}
		device, err := h.pickDevice(r.Context(), body.Device, "")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if _, err := ExtractTicket(body.Ticket); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 55*time.Second)
		defer cancel()
		reply, err := h.callAgent(ctx, device, WireMessage{Action: "pair", Ticket: body.Ticket})
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, err.Error())
			return
		}
		if !reply.OK {
			writeJSONError(w, http.StatusBadRequest, reply.Error)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"device":  device,
			"message": reply.Message,
			"status":  reply.Status,
		})
	})

	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "Метод не поддерживается")
			return
		}
		var body struct {
			Device string `json:"device"`
			Name   string `json:"name"`
			Preset string `json:"preset"`
			Actor  string `json:"actor"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "Некорректный JSON")
			return
		}
		device, err := h.pickDevice(r.Context(), body.Device, "")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if strings.TrimSpace(body.Name) == "" {
			writeJSONError(w, http.StatusBadRequest, "Укажите имя токена")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		reply, err := h.callAgent(ctx, device, WireMessage{
			Action: "token",
			Name:   body.Name,
			Preset: body.Preset,
			Actor:  body.Actor,
		})
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, err.Error())
			return
		}
		if !reply.OK {
			writeJSONError(w, http.StatusBadRequest, reply.Error)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"device": device,
			"token":  reply.Token,
			"status": reply.Status,
		})
	})

	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": msg})
}

const panelHTML = `<!doctype html>
<html lang="ru">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>music.nikgob — авторизация агента</title>
<style>
  :root { color-scheme: dark; --bg: #111318; --card: #1a1e26; --border: #2a303c; --text: #e8ecf2; --muted: #98a2b3; --accent: #5b8def; --ok: #33cc66; --warn: #f0ad4e; --err: #ef5350; }
  * { box-sizing: border-box; }
  body { margin: 0; padding: 24px; font: 15px/1.5 system-ui, -apple-system, sans-serif; background: var(--bg); color: var(--text); max-width: 860px; margin-inline: auto; }
  h1 { margin: 0 0 6px; font-size: 22px; }
  .sub { color: var(--muted); margin: 0 0 20px; }
  .bar { display: flex; gap: 10px; align-items: center; margin-bottom: 18px; }
  .card { background: var(--card); border: 1px solid var(--border); border-radius: 12px; padding: 18px; margin-bottom: 16px; }
  .head { display: flex; justify-content: space-between; align-items: center; gap: 12px; flex-wrap: wrap; margin-bottom: 12px; }
  .title { font-size: 17px; font-weight: 600; }
  .badge { font-size: 12px; padding: 3px 9px; border-radius: 999px; font-weight: 600; }
  .badge.ok { background: rgba(51,204,102,.15); color: var(--ok); }
  .badge.wait { background: rgba(240,173,78,.15); color: var(--warn); }
  .badge.off { background: rgba(152,162,179,.15); color: var(--muted); }
  .code-box { display: flex; align-items: center; gap: 14px; background: #0d1015; border: 1px dashed var(--accent); border-radius: 10px; padding: 14px 16px; margin: 12px 0; flex-wrap: wrap; }
  .code { font: 700 28px/1 ui-monospace, SFMono-Regular, monospace; letter-spacing: 4px; color: #fff; }
  .meta { color: var(--muted); font-size: 13px; margin: 6px 0; }
  .members { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 8px; }
  .chip { font-size: 12px; background: #232834; border: 1px solid var(--border); border-radius: 6px; padding: 3px 8px; }
  .row { display: flex; gap: 8px; margin-top: 10px; flex-wrap: wrap; }
  input, select { background: #0d1015; border: 1px solid var(--border); color: var(--text); border-radius: 8px; padding: 8px 10px; font: inherit; }
  input[type=text] { flex: 1; min-width: 220px; }
  button { background: var(--accent); color: #fff; border: 0; border-radius: 8px; padding: 8px 14px; font: inherit; font-weight: 600; cursor: pointer; }
  button.sec { background: #272d3a; color: var(--text); }
  button:disabled { opacity: .55; cursor: default; }
  details { margin-top: 14px; border-top: 1px solid var(--border); padding-top: 10px; }
  summary { cursor: pointer; color: var(--muted); font-size: 14px; }
  .msg { margin-top: 10px; font-size: 14px; padding: 8px 10px; border-radius: 8px; display: none; word-break: break-all; }
  .msg.ok { display: block; background: rgba(51,204,102,.12); color: var(--ok); }
  .msg.err { display: block; background: rgba(239,83,80,.14); color: var(--err); }
  .token-out { font-family: ui-monospace, SFMono-Regular, monospace; user-select: all; }
</style>
</head>
<body>
<h1>Авторизация music.nikgob</h1>
<p class="sub">Привязка агента <code>nikgobd</code> на колонке в домашнюю Межсеть по 6-значному коду или тикету приглашения, а также выпуск API-токенов.</p>
<div class="bar">
  <button class="sec" onclick="loadStatus()">Обновить список</button>
  <span id="global-msg" class="meta"></span>
</div>
<div id="list"></div>

<script>
const base = location.pathname.endsWith("/") ? location.pathname : location.pathname + "/";

async function api(method, path, body) {
  const opts = { method, headers: { "X-Marusya-Panel": "1" } };
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(base + path, opts);
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || ("HTTP " + res.status));
  return data;
}

function esc(s) {
  return String(s ?? "").replace(/[&<>"']/g, c => ({ "&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;" }[c]));
}

function fmtCode(c) {
  return c && c.length === 6 ? c.slice(0, 3) + " " + c.slice(3) : c;
}

async function copyText(text, btn) {
  try {
    await navigator.clipboard.writeText(text);
    const old = btn.textContent;
    btn.textContent = "Скопировано";
    setTimeout(() => btn.textContent = old, 1500);
  } catch {}
}

function showMsg(el, ok, html) {
  if (!el) return;
  el.className = "msg " + (ok ? "ok" : "err");
  el.innerHTML = html;
}

async function refreshDevice(device, card, btn) {
  btn.disabled = true;
  try {
    await api("POST", "refresh", { device });
    await loadStatus();
  } catch (e) {
    showMsg(card.querySelector(".msg"), false, esc(e.message));
  } finally {
    btn.disabled = false;
  }
}

async function pairDevice(device, card, form) {
  const input = form.querySelector("input[name=ticket]");
  const btn = form.querySelector("button[type=submit]");
  const msgEl = card.querySelector(".msg");
  const ticket = input.value.trim();
  if (!ticket) return;
  btn.disabled = true;
  showMsg(msgEl, true, "Привязка к Межсети…");
  try {
    const res = await api("POST", "pair", { device, ticket });
    input.value = "";
    await loadStatus();
    const updatedCard = [...document.querySelectorAll(".card")].find(c => c.dataset.device === device);
    showMsg((updatedCard || card).querySelector(".msg"), true, esc(res.message || "Устройство привязано"));
  } catch (e) {
    showMsg(msgEl, false, esc(e.message));
  } finally {
    btn.disabled = false;
  }
}

async function createToken(device, card, form) {
  const name = form.querySelector("input[name=name]").value.trim();
  const preset = form.querySelector("select[name=preset]").value;
  const actor = form.querySelector("select[name=actor]").value;
  const btn = form.querySelector("button[type=submit]");
  const msgEl = card.querySelector(".msg");
  if (!name) return;
  btn.disabled = true;
  try {
    const res = await api("POST", "token", { device, name, preset, actor });
    showMsg(msgEl, true, 'API-токен (показывается один раз): <span class="token-out">' + esc(res.token) + '</span>');
  } catch (e) {
    showMsg(msgEl, false, esc(e.message));
  } finally {
    btn.disabled = false;
  }
}

function renderCard(item) {
  const dev = item.device;
  const st = item.status;
  let badge = '<span class="badge off">Нет данных от плагина</span>';
  let body = '<p class="meta">Убедитесь, что плагин <code>nikgob</code> установлен и включён на колонке.</p>';

  if (st) {
    if (st.paired) {
      badge = '<span class="badge ok">Подключено к Межсети</span>';
      const members = (st.members || []).map(m => '<span class="chip">' + esc(m.name || m.node.slice(0, 8)) + ' (' + esc(m.kind) + ')</span>').join("");
      body = '<div class="meta">Устройство: <b>' + esc(st.name || "—") + '</b> · роль: <code>' + esc(st.scope || "—") + '</code> · демон: ' + (st.running ? "запущен" : "остановлен") + '</div>'
           + (members ? '<div class="members">' + members + '</div>' : '');
    } else if (st.pair_code) {
      badge = '<span class="badge wait">Ожидает привязки</span>';
      body = '<div class="code-box"><span class="code">' + esc(fmtCode(st.pair_code)) + '</span>'
           + '<button class="sec copy-code" type="button" data-code="' + esc(st.pair_code) + '">Копировать код</button>'
           + '<span class="meta">Введите этот код в music.nikgob → Настройки → Межсеть → Подключить</span></div>';
    } else {
      badge = '<span class="badge off">' + (st.running ? "Не привязано (код недоступен)" : "nikgobd не запущен") + '</span>';
      body = '<p class="meta">Каталог данных: <code>' + esc(st.data_dir || "—") + '</code>. Можно привязать по тикету даже при остановленном демоне.</p>';
    }
  }

  const card = document.createElement("div");
  card.className = "card";
  card.dataset.device = dev;
  card.innerHTML = '<div class="head"><span class="title">' + esc(dev) + '</span>'
    + '<div style="display:flex;gap:8px;align-items:center">' + badge
    + '<button class="sec refresh-btn" type="button">Обновить</button></div></div>'
    + body
    + '<form class="row pair-form">'
    + '<input type="text" name="ticket" placeholder="Тикет приглашения (nkm1... или команда nikgobd pair ...)" autocomplete="off">'
    + '<button type="submit">Привязать по тикету</button>'
    + '</form>'
    + '<details><summary>Выпустить API-токен (только при остановленном nikgobd)</summary>'
    + '<form class="row token-form">'
    + '<input type="text" name="name" placeholder="Имя токена (например, Маруся)" value="Маруся">'
    + '<select name="preset"><option value="control">control (управление)</option><option value="full">full (полный)</option><option value="read">read (чтение)</option></select>'
    + '<select name="actor"><option value="assistant">assistant</option><option value="agent">agent</option><option value="owner">owner</option><option value="guest">guest</option></select>'
    + '<button type="submit" class="sec">Создать токен</button>'
    + '</form></details>'
    + '<div class="msg"></div>';

  card.querySelector(".refresh-btn").addEventListener("click", e => refreshDevice(dev, card, e.currentTarget));
  const copyBtn = card.querySelector(".copy-code");
  if (copyBtn) copyBtn.addEventListener("click", () => copyText(copyBtn.dataset.code, copyBtn));
  card.querySelector(".pair-form").addEventListener("submit", e => { e.preventDefault(); pairDevice(dev, card, e.currentTarget); });
  card.querySelector(".token-form").addEventListener("submit", e => { e.preventDefault(); createToken(dev, card, e.currentTarget); });
  return card;
}

async function loadStatus() {
  const g = document.getElementById("global-msg");
  try {
    const data = await api("GET", "status");
    const list = document.getElementById("list");
    const devices = data.devices || [];
    list.innerHTML = "";
    if (!devices.length) {
      list.innerHTML = '<div class="card"><p class="meta">Нет подключённых колонок.</p></div>';
    } else {
      for (const item of devices) list.appendChild(renderCard(item));
    }
    g.textContent = "Обновлено: " + new Date().toLocaleTimeString();
  } catch (e) {
    g.textContent = "Ошибка: " + e.message;
  }
}

loadStatus();
</script>
</body>
</html>
`
