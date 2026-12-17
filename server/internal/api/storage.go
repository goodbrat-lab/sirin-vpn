package api

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"

	"sirin/server/internal/filelock"
)

const touchDiskWriteInterval = 10 * time.Minute

// Storage обеспечивает потокобезопасную работу с базой клиентов.
type Storage struct {
	path    string
	mu      sync.RWMutex
	data    ClientsFile
	modTime time.Time
	size    int64
	loaded  bool
}

// NewStorage открывает или создаёт clients.json по указанному пути.
func NewStorage(path string) (*Storage, error) {
	s := &Storage{
		path: path,
		data: ClientsFile{
			Clients: make(map[string]*Client),
		},
	}

	if err := s.withFileLock(s.loadOrCreate); err != nil {
		return nil, fmt.Errorf("storage init: %w", err)
	}

	return s, nil
}

func (s *Storage) withFileLock(fn func() error) error {
	return filelock.WithLock(s.path+".lock", fn)
}

// reloadIfChangedLocked перечитывает файл с диска только если изменился mtime или размер.
func (s *Storage) reloadIfChangedLocked() error {
	if s.loaded {
		if info, err := os.Stat(s.path); err == nil {
			if info.ModTime().Equal(s.modTime) && info.Size() == s.size {
				return nil
			}
		}
	}
	return s.loadOrCreate()
}

func (s *Storage) loadOrCreate() error {
	dir := filepath.Dir(s.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}

	data, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return s.saveLocked()
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", s.path, err)
	}

	if len(data) == 0 {
		return s.saveLocked()
	}

	var file ClientsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return fmt.Errorf("parse %s: %w", s.path, err)
	}

	if file.Clients == nil {
		file.Clients = make(map[string]*Client)
	}
	s.data = file
	if info, statErr := os.Stat(s.path); statErr == nil {
		s.modTime = info.ModTime()
		s.size = info.Size()
		s.loaded = true
	}

	return nil
}

// Reload перечитывает данные с диска, если файл был изменён внешним процессом.
func (s *Storage) Reload() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadOrCreate()
}

func (s *Storage) saveLocked() error {
	data, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}

	tmp := fmt.Sprintf("%s.tmp.%d", s.path, time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return fmt.Errorf("write tmp: %w", err)
	}

	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename: %w", err)
	}

	if info, statErr := os.Stat(s.path); statErr == nil {
		s.modTime = info.ModTime()
		s.size = info.Size()
		s.loaded = true
	}

	return nil
}

// Get возвращает копию клиента по UUID, перечитывая диск только при изменении файла.
func (s *Storage) Get(key string) (*Client, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.reloadIfChangedLocked()

	c, ok := s.data.Clients[key]
	if !ok {
		return nil, false
	}
	clone := *c
	return &clone, true
}

// Touch обновляет LastSeen и привязывает deviceID при необходимости.
func (s *Storage) Touch(key string, deviceIDs ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withFileLock(func() error {
		if err := s.loadOrCreate(); err != nil {
			return err
		}

		c, ok := s.data.Clients[key]
		if !ok {
			return fmt.Errorf("client %s not found", key)
		}

		now := time.Now().UTC()
		c.LastSeen = &now

		if len(deviceIDs) > 0 && deviceIDs[0] != "" {
			if c.DeviceID == "" {
				c.DeviceID = deviceIDs[0]
			}
		}

		return s.saveLocked()
	})
}

// maxTrackedDevices — потолок списка устройств, когда лимит не задан (защита от раздувания clients.json).
const maxTrackedDevices = 16

// deviceListLocked возвращает актуальный список устройств клиента с учётом устаревшего поля DeviceID.
func deviceListLocked(c *Client) []string {
	list := append([]string(nil), c.DeviceIDs...)
	if c.DeviceID != "" {
		for _, d := range list {
			if d == c.DeviceID {
				return list
			}
		}
		list = append([]string{c.DeviceID}, list...)
	}
	return list
}

// TouchDevice обновляет LastSeen и применяет лимит устройств («семейный ключ»).
// Возвращает allowed=false, если устройство новое, а лимит MaxDevices уже исчерпан.
// MaxDevices <= 0 — без ограничения (устройства лишь учитываются).
// Запись LastSeen на диск троттлится (не чаще раза в 10 минут), если не привязано новое устройство.
func (s *Storage) TouchDevice(key, deviceID string) (allowed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.reloadIfChangedLocked()

	c, ok := s.data.Clients[key]
	if !ok {
		return false, fmt.Errorf("client %s not found", key)
	}

	eval := func(c *Client) (isAllowed bool, newDevice bool, legacyMigrated bool, staleLastSeen bool, list []string) {
		list = deviceListLocked(c)
		isAllowed = true
		legacyMigrated = len(list) != len(c.DeviceIDs)

		if deviceID != "" {
			known := false
			for _, d := range list {
				if d == deviceID {
					known = true
					break
				}
			}
			if !known {
				switch {
				case c.MaxDevices > 0 && len(list) >= c.MaxDevices:
					isAllowed = false
				case c.MaxDevices <= 0 && len(list) >= maxTrackedDevices:
					// без лимита: просто не расширяем список дальше
				default:
					list = append(list, deviceID)
					newDevice = true
				}
			}
		}
		if isAllowed {
			staleLastSeen = c.LastSeen == nil || time.Since(*c.LastSeen) >= touchDiskWriteInterval
		}
		return isAllowed, newDevice, legacyMigrated, staleLastSeen, list
	}

	isAllowed, newDevice, legacyMigrated, staleLastSeen, _ := eval(c)
	if !newDevice && !legacyMigrated && !staleLastSeen {
		return isAllowed, nil
	}

	err = s.withFileLock(func() error {
		if loadErr := s.loadOrCreate(); loadErr != nil {
			return loadErr
		}
		c, ok = s.data.Clients[key]
		if !ok {
			allowed = false
			return fmt.Errorf("client %s not found", key)
		}
		var newDev, legMig, staleLS bool
		var list []string
		allowed, newDev, legMig, staleLS, list = eval(c)
		if !newDev && !legMig && !staleLS {
			return nil
		}
		if allowed && (staleLS || newDev || legMig) {
			now := time.Now().UTC()
			c.LastSeen = &now
		}
		c.DeviceIDs = list
		if len(list) > 0 {
			c.DeviceID = list[0]
		}
		return s.saveLocked()
	})
	return allowed, err
}

// SetMaxDevices задаёт лимит устройств клиента (0 — без ограничения).
func (s *Storage) SetMaxDevices(key string, n int) error {
	if n < 0 {
		n = 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withFileLock(func() error {
		if err := s.loadOrCreate(); err != nil {
			return err
		}
		c, ok := s.data.Clients[key]
		if !ok {
			return fmt.Errorf("client %s not found", key)
		}
		c.MaxDevices = n
		return s.saveLocked()
	})
}

// UnbindDevice отвязывает устройство от ключа; пустой deviceID отвязывает все устройства.
func (s *Storage) UnbindDevice(key, deviceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withFileLock(func() error {
		if err := s.loadOrCreate(); err != nil {
			return err
		}
		c, ok := s.data.Clients[key]
		if !ok {
			return fmt.Errorf("client %s not found", key)
		}
		if deviceID == "" {
			c.DeviceIDs = nil
			c.DeviceID = ""
			return s.saveLocked()
		}
		var kept []string
		for _, d := range deviceListLocked(c) {
			if d != deviceID {
				kept = append(kept, d)
			}
		}
		c.DeviceIDs = kept
		if len(kept) > 0 {
			c.DeviceID = kept[0]
		} else {
			c.DeviceID = ""
		}
		return s.saveLocked()
	})
}

// Add создаёт нового клиента с relay_id = 0.
func (s *Storage) Add(name string, daysValid int) (*Client, error) {
	return s.AddWithRelay(name, daysValid, 0)
}

// AddWithRelay создаёт нового клиента с указанным relay_id.
func (s *Storage) AddWithRelay(name string, daysValid int, relayID int) (*Client, error) {
	return s.AddWithOptions(name, daysValid, relayID, 0, "")
}

// AddWithOptions создаёт нового клиента со всеми параметрами за одну атомарную запись.
func (s *Storage) AddWithOptions(name string, daysValid, relayID, maxDevices int, comment string) (*Client, error) {
	if maxDevices < 0 {
		maxDevices = 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var created *Client
	err := s.withFileLock(func() error {
		if err := s.loadOrCreate(); err != nil {
			return err
		}

		newUUID := uuid.New().String()
		now := time.Now().UTC()

		c := &Client{
			UUID:       newUUID,
			Name:       name,
			CreatedAt:  now,
			Revoked:    false,
			RelayID:    relayID,
			MaxDevices: maxDevices,
			Comment:    comment,
		}

		if daysValid > 0 {
			exp := now.Add(time.Duration(daysValid) * 24 * time.Hour)
			c.ExpiresAt = &exp
		}

		s.data.Clients[newUUID] = c

		if err := s.saveLocked(); err != nil {
			delete(s.data.Clients, newUUID)
			return err
		}

		clone := *c
		created = &clone
		return nil
	})
	return created, err
}

// SetRelayID изменяет relay_id клиента и сохраняет на диск.
func (s *Storage) SetRelayID(key string, relayID int) (*Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var updated *Client
	err := s.withFileLock(func() error {
		if err := s.loadOrCreate(); err != nil {
			return err
		}

		c, ok := s.data.Clients[key]
		if !ok {
			return fmt.Errorf("client %s not found", key)
		}

		c.RelayID = relayID
		if err := s.saveLocked(); err != nil {
			return err
		}

		clone := *c
		updated = &clone
		return nil
	})
	return updated, err
}

// Revoke отзывает клиента.
func (s *Storage) Revoke(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withFileLock(func() error {
		if err := s.loadOrCreate(); err != nil {
			return err
		}

		c, ok := s.data.Clients[key]
		if !ok {
			return fmt.Errorf("client %s not found", key)
		}

		c.Revoked = true
		return s.saveLocked()
	})
}

// Delete удаляет клиента.
func (s *Storage) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withFileLock(func() error {
		if err := s.loadOrCreate(); err != nil {
			return err
		}

		if _, ok := s.data.Clients[key]; !ok {
			return fmt.Errorf("client %s not found", key)
		}

		delete(s.data.Clients, key)
		return s.saveLocked()
	})
}

// List возвращает список всех клиентов.
func (s *Storage) List() []*Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.reloadIfChangedLocked()

	res := make([]*Client, 0, len(s.data.Clients))
	for _, c := range s.data.Clients {
		clone := *c
		res = append(res, &clone)
	}
	return res
}

// Count возвращает количество клиентов.
func (s *Storage) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.reloadIfChangedLocked()
	return len(s.data.Clients)
}
