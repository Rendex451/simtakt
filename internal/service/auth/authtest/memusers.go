// Package authtest — хранилище пользователей в памяти для тестов.
package authtest

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"aura-mngr/internal/repository"
)

// MemUsers ведёт себя как repository.Users, включая ошибки ErrUserNotFound и
// ErrUserExists.
type MemUsers struct {
	mu    sync.Mutex
	users map[string]repository.User
	// Err, если задана, возвращается из всех методов — имитация сбоя БД.
	Err error
}

func NewMemUsers() *MemUsers {
	return &MemUsers{users: map[string]repository.User{}}
}

func (m *MemUsers) Get(_ context.Context, username string) (*repository.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return nil, m.Err
	}
	u, ok := m.users[username]
	if !ok {
		return nil, fmt.Errorf("%w: %s", repository.ErrUserNotFound, username)
	}
	return &u, nil
}

func (m *MemUsers) Create(_ context.Context, username, hash, role, env string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	if _, ok := m.users[username]; ok {
		return fmt.Errorf("%w: %s", repository.ErrUserExists, username)
	}
	m.users[username] = repository.User{Username: username, PasswordHash: hash, Role: role, Env: env, CreatedAt: time.Now()}
	return nil
}

func (m *MemUsers) UpdatePassword(_ context.Context, username, hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	u, ok := m.users[username]
	if !ok {
		return fmt.Errorf("%w: %s", repository.ErrUserNotFound, username)
	}
	u.PasswordHash = hash
	m.users[username] = u
	return nil
}

func (m *MemUsers) Delete(_ context.Context, username string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	if _, ok := m.users[username]; !ok {
		return fmt.Errorf("%w: %s", repository.ErrUserNotFound, username)
	}
	delete(m.users, username)
	return nil
}

func (m *MemUsers) List(context.Context) ([]repository.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return nil, m.Err
	}
	out := make([]repository.User, 0, len(m.users))
	for _, u := range m.users {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Username < out[j].Username })
	return out, nil
}

func (m *MemUsers) UpsertAdmin(_ context.Context, username, hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	u, ok := m.users[username]
	if !ok {
		u = repository.User{Username: username, Role: "admin", Env: "prod", CreatedAt: time.Now()}
	}
	u.PasswordHash = hash
	m.users[username] = u
	return nil
}
