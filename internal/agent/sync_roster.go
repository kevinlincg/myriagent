package agent

import (
	"encoding/json"
	"log"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 裝置名冊給桌面（Go 版自己的 DevicesUpdate；C# 的桌面從目錄與信任名冊拿）：伺服器在連上時與名冊變了時整份送來
// （網頁的 DeviceView：名稱、在線、版本、撤銷…），桌面存起來，放進 init.remote.devices，並以 devices 訊息整份取代送給網頁。
// 這台自己的那一筆 self 設為 true；連線中斷時全部標成離線（最後上線時間照舊），解除配對後清空。

const rosterMaxDevices = 256

func init() {
	registerSyncMsg(syncproto.MDevicesUpdate, func(s *syncer, conn *syncConn, data json.RawMessage) {
		var u syncproto.DevicesUpdate
		if json.Unmarshal(data, &u) != nil || len(u.Devices) > rosterMaxDevices {
			log.Printf("同步：DevicesUpdate 格式不對，略過")
			return
		}
		list := make([]map[string]any, 0, len(u.Devices))
		for _, d := range u.Devices {
			if id, _ := d["id"].(string); !syncproto.IsDeviceID(id) {
				log.Printf("同步：DevicesUpdate 裡有不合格的 deviceId，整則略過")
				return
			}
			list = append(list, d)
		}
		s.setRoster(list)
	})
}

func (s *syncer) setRoster(list []map[string]any) {
	st := statsOf(s.h)
	st.mu.Lock()
	st.roster = list
	st.mu.Unlock()
	s.pushRoster()
}

// rosterOffline：連線中斷：其他台的在線狀態未知，全部標成離線；已解除配對就清空
func (s *syncer) rosterOffline() {
	s.mu.Lock()
	paired := s.cfg != nil
	s.mu.Unlock()
	st := statsOf(s.h)
	st.mu.Lock()
	if !paired {
		st.roster, st.selfID = nil, ""
	} else {
		out := make([]map[string]any, 0, len(st.roster))
		for _, d := range st.roster {
			c := make(map[string]any, len(d))
			for k, v := range d {
				c[k] = v
			}
			c["online"] = false
			out = append(out, c)
		}
		st.roster = out
	}
	st.mu.Unlock()
	s.pushRoster()
}

func (s *syncer) pushRoster() {
	msg := map[string]any{"type": "devices", "devices": rosterDevices(s.h)}
	s.h.mu.Lock()
	s.h.broadcast(msg)
	s.h.mu.Unlock()
}

// rosterDevices：init.remote.devices 與 devices 訊息的內容（這台自己的那筆 self＝true；沒有名冊是空陣列）
func rosterDevices(h *Hub) []any {
	st := statsOf(h)
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]any, 0, len(st.roster))
	for _, d := range st.roster {
		c := make(map[string]any, len(d))
		for k, v := range d {
			c[k] = v
		}
		c["self"] = st.selfID != "" && d["id"] == st.selfID
		out = append(out, c)
	}
	return out
}
