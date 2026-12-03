package api

import (
	"net/http"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
)

func (s *Server) handleNotifyStatus(w http.ResponseWriter, r *http.Request) {
	st, err := s.settingsMap()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取设置失败")
		return
	}
	logOnly := make([]string, 0, len(config.LogOnlyEvents))
	for k := range config.LogOnlyEvents {
		logOnly = append(logOnly, k)
	}
	writeOK(w, map[string]interface{}{
		"telegram_enabled":        st["telegram_enabled"],
		"telegram_chat_id":        st["telegram_chat_id"],
		"email_enabled":           st["email_enabled"],
		"notify_proxy":            st["notify_proxy"],
		"notify_instance_status":  st["notify_instance_status"],
		"notify_threshold_alarm":  st["notify_threshold_alarm"],
		"notify_group_change":     st["notify_group_change"],
		"notify_update_available": st["notify_update_available"],
		"notify_daily_report":     st["notify_daily_report"],
		"daily_report_enabled":    st["daily_report_enabled"],
		"daily_report_time":       st["daily_report_time"],
		"bot_enabled":             st["bot_enabled"],
		"log_only_events":         logOnly,
	})
}

func (s *Server) handleNotifyTest(w http.ResponseWriter, r *http.Request) {
	if s.Notifier == nil {
		notImplemented(w)
		return
	}
	if err := s.Notifier.Test(r.Context()); err != nil {
		writeErr(w, http.StatusBadGateway, "通知测试失败："+err.Error())
		return
	}
	writeOK(w, map[string]interface{}{"ok": true})
}

func (s *Server) handleTelegramCheck(w http.ResponseWriter, r *http.Request) {
	if s.Notifier != nil {
		res, err := s.Notifier.CheckTelegram(r.Context())
		if err != nil {
			writeErr(w, http.StatusBadGateway, "Telegram 检查失败："+err.Error())
			return
		}
		writeOK(w, res)
		return
	}
	if s.Bot != nil && s.Bot.IsConfigured() {
		writeOK(w, map[string]interface{}{"ok": true, "via": "bot"})
		return
	}
	notImplemented(w)
}

func (s *Server) handleDailyPreview(w http.ResponseWriter, r *http.Request) {
	if s.Notifier == nil {
		notImplemented(w)
		return
	}
	text, err := s.Notifier.DailyPreview(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "生成日报预览失败："+err.Error())
		return
	}
	writeOK(w, map[string]interface{}{"preview": text})
}

func (s *Server) handleTestDaily(w http.ResponseWriter, r *http.Request) {
	if s.Notifier == nil {
		notImplemented(w)
		return
	}
	if err := s.Notifier.TestDaily(r.Context()); err != nil {
		writeErr(w, http.StatusBadGateway, "日报测试失败："+err.Error())
		return
	}
	writeOK(w, map[string]interface{}{"ok": true})
}

func (s *Server) handleSendDaily(w http.ResponseWriter, r *http.Request) {
	if s.Notifier == nil {
		notImplemented(w)
		return
	}
	if err := s.Notifier.SendDaily(r.Context()); err != nil {
		writeErr(w, http.StatusBadGateway, "发送日报失败："+err.Error())
		return
	}
	writeOK(w, map[string]interface{}{"ok": true})
}
