package server

import (
	"encoding/json"
	"log"
	"net"
	"os"
	"time"

	"golang.org/x/crypto/chacha20poly1305"

	"sirin/server/internal/obfs"
)

// loadAllowedUUIDs оставлена для обратной совместимости тестов.
func loadAllowedUUIDs(storagePath string, fallback []string) ([]string, time.Time, error) {
	uuids, _, modTime, err := loadAllowedClients(storagePath, fallback)
	return uuids, modTime, err
}

// loadAllowedClients читает актуальные UUID и их ExpiresAt из clients.json.
func loadAllowedClients(storagePath string, fallback []string) ([]string, map[string]time.Time, time.Time, error) {
	if storagePath == "" {
		storagePath = "/etc/sirin/clients.json"
	}
	expMap := make(map[string]time.Time)
	fi, err := os.Stat(storagePath)
	if err != nil {
		return fallback, expMap, time.Time{}, nil // файла нет — fallback
	}
	data, err := os.ReadFile(storagePath)
	if err != nil {
		return fallback, expMap, time.Time{}, err
	}
	var file struct {
		Clients map[string]struct {
			UUID      string    `json:"uuid"`
			ExpiresAt time.Time `json:"expires_at"`
			Revoked   bool      `json:"revoked"`
		} `json:"clients"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return fallback, expMap, time.Time{}, err
	}
	now := time.Now()
	seen := make(map[string]bool)
	var result []string
	for _, c := range file.Clients {
		if c.Revoked {
			continue
		}
		if !c.ExpiresAt.IsZero() && c.ExpiresAt.Before(now) {
			continue
		}
		if c.UUID == "" {
			continue
		}
		seen[c.UUID] = true
		result = append(result, c.UUID)
		if !c.ExpiresAt.IsZero() {
			expMap[c.UUID] = c.ExpiresAt
		}
	}
	// Добавить статические UUID из toml (если ещё нет)
	for _, u := range fallback {
		if !seen[u] && u != "" {
			result = append(result, u)
		}
	}
	return result, expMap, fi.ModTime(), nil
}

// syncClientsLoop проверяет clients.json каждые 2 секунды.
// Если mtime изменился ИЛИ истёк срок одного из активных клиентов — обновляет wrapKeys и закрывает сессии.
func (s *Server) syncClientsLoop(stopCh <-chan struct{}) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			s.syncClientsOnce()
		}
	}
}

func (s *Server) syncClientsOnce() {
	fi, err := os.Stat(s.clientsPath)
	if err != nil {
		return // файла нет — нечего синхронизировать
	}
	now := time.Now()
	mtimeChanged := fi.ModTime().After(s.clientsModTime)

	// Даже если mtime clients.json не менялся, раз в минуту проверяем истечение ExpiresAt
	hasNewlyExpired := false
	if !mtimeChanged {
		s.wrapMu.RLock()
		if now.Sub(s.lastExpiryChk) >= 30*time.Second {
			for _, exp := range s.activeExpires {
				if !exp.IsZero() && exp.Before(now) {
					hasNewlyExpired = true
					break
				}
			}
		} else {
			s.wrapMu.RUnlock()
			return
		}
		s.wrapMu.RUnlock()
		if !hasNewlyExpired {
			s.wrapMu.Lock()
			s.lastExpiryChk = now
			s.wrapMu.Unlock()
			return
		}
	}

	uuids, expMap, modTime, err := loadAllowedClients(s.clientsPath, s.cfg.AllowedUUIDs)
	if err != nil {
		log.Printf("[Sirin Server] syncClients: %v", err)
		return
	}

	// Строим новый wrapKeys и предвычисленные AEAD-записи (переиспользуя кэш для известных UUID)
	s.wrapMu.RLock()
	oldKeys := make(map[string][]byte, len(s.wrapKeys))
	for k, v := range s.wrapKeys {
		oldKeys[k] = v
	}
	s.wrapMu.RUnlock()

	newKeys := make(map[string][]byte, len(uuids))
	newEntries := make([]keyEntry, 0, len(uuids))
	allowedMap := make(map[string]bool, len(uuids))
	for _, uuid := range uuids {
		allowedMap[uuid] = true
		key, ok := oldKeys[uuid]
		if !ok {
			var derr error
			key, derr = obfs.DeriveWrapKey(uuid)
			if derr != nil {
				log.Printf("[Sirin Server] derive key %s: %v", uuid, derr)
				continue
			}
			log.Printf("[Sirin Server] Новый ключ: %s", uuid)
		}
		aead, aerr := chacha20poly1305.New(key)
		if aerr != nil {
			continue
		}
		newKeys[uuid] = key
		newEntries = append(newEntries, keyEntry{uuid: uuid, key: key, aead: aead})
	}

	s.wrapMu.Lock()
	s.wrapKeys = newKeys
	s.wrapEntries = newEntries
	s.activeExpires = expMap
	s.clientsModTime = modTime
	s.lastExpiryChk = now
	s.wrapMu.Unlock()

	// Сбрасываем активные сессии для отозванных/удалённых/просроченных клиентов
	// (без вложенного взятия sess.mu внутри s.mu!)
	s.mu.RLock()
	var victims []struct {
		key   string
		sess  *Session
		tunIP net.IP
		uuid  string
	}
	for k, sess := range s.sessions {
		if !allowedMap[sess.clientUUID] {
			victims = append(victims, struct {
				key   string
				sess  *Session
				tunIP net.IP
				uuid  string
			}{key: k, sess: sess, uuid: sess.clientUUID})
		}
	}
	s.mu.RUnlock()

	for i := range victims {
		victims[i].tunIP = victims[i].sess.TunIP()
	}

	if len(victims) > 0 {
		s.mu.Lock()
		for _, v := range victims {
			if cur, ok := s.sessions[v.key]; ok && cur == v.sess {
				delete(s.sessions, v.key)
				if v.tunIP != nil {
					if s.byTunIP[v.tunIP.String()] == v.sess {
						delete(s.byTunIP, v.tunIP.String())
					}
				}
			}
		}
		s.mu.Unlock()
		for _, v := range victims {
			v.sess.SetState(StateClosed)
			v.sess.CloseTCP()
			log.Printf("[Sirin Server] Сессия %s закрыта (клиент %s отозван, истёк или удалён)", v.key, v.uuid)
		}
	}

	log.Printf("[Sirin Server] Ключи синхронизированы: %d активных, закрыто сессий: %d", len(newKeys), len(victims))
}
