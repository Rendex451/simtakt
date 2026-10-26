package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrUserNotFound — пользователя нет. Вызывающий отличает это от сбоя БД:
// одно — 404, другое — 500.
var ErrUserNotFound = errors.New("user not found")

// ErrUserExists — пользователь с таким именем уже есть.
var ErrUserExists = errors.New("user already exists")

type User struct {
	Username     string
	PasswordHash string
	Role         string
	Env          string
	CreatedAt    time.Time
}

// Users — пользователи в PostgreSQL. Схема таблицы совпадает с v1.
type Users struct {
	pool *pgxpool.Pool
}

func NewUsers(pool *pgxpool.Pool) *Users {
	return &Users{pool: pool}
}

func (r *Users) Get(ctx context.Context, username string) (*User, error) {
	var u User
	err := r.pool.QueryRow(ctx,
		`SELECT username, password_hash, role, env, created_at FROM users WHERE username = $1`, username,
	).Scan(&u.Username, &u.PasswordHash, &u.Role, &u.Env, &u.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrUserNotFound, username)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get user %s: %w", username, err)
	}
	return &u, nil
}

func (r *Users) Create(ctx context.Context, username, passwordHash, role, env string) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO users (username, password_hash, role, env, created_at) VALUES ($1, $2, $3, $4, NOW())`,
		username, passwordHash, role, env)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23505" {
		return fmt.Errorf("%w: %s", ErrUserExists, username)
	}
	if err != nil {
		return fmt.Errorf("failed to create user %s: %w", username, err)
	}
	return nil
}

func (r *Users) UpdatePassword(ctx context.Context, username, passwordHash string) error {
	tag, err := r.pool.Exec(ctx, `UPDATE users SET password_hash = $2 WHERE username = $1`, username, passwordHash)
	if err != nil {
		return fmt.Errorf("failed to update password of %s: %w", username, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: %s", ErrUserNotFound, username)
	}
	return nil
}

func (r *Users) Delete(ctx context.Context, username string) error {
	tag, err := r.pool.Exec(ctx, `DELETE FROM users WHERE username = $1`, username)
	if err != nil {
		return fmt.Errorf("failed to delete user %s: %w", username, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: %s", ErrUserNotFound, username)
	}
	return nil
}

func (r *Users) List(ctx context.Context) ([]User, error) {
	rows, err := r.pool.Query(ctx, `SELECT username, password_hash, role, env, created_at FROM users ORDER BY created_at`)
	if err != nil {
		return nil, fmt.Errorf("failed to list users: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (User, error) {
		var u User
		err := row.Scan(&u.Username, &u.PasswordHash, &u.Role, &u.Env, &u.CreatedAt)
		return u, err
	})
}

// UpsertAdmin создаёт встроенного admin или обновляет его пароль.
func (r *Users) UpsertAdmin(ctx context.Context, username, passwordHash string) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO users (username, password_hash, role, env, created_at)
		VALUES ($1, $2, 'admin', 'prod', NOW())
		ON CONFLICT (username) DO UPDATE SET password_hash = $2`, username, passwordHash)
	if err != nil {
		return fmt.Errorf("failed to upsert admin user: %w", err)
	}
	return nil
}
