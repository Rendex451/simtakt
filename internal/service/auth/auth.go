// Package auth — пользователи, роли, окружения и JWT (как в v1).
package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"aura-mngr/internal/repository"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

const (
	RoleAdmin     = "admin"
	RoleDeveloper = "developer"
)

// Окружения фиксированы: env участвует в авторизации (RequireEnv) и в метке
// aura.dev/env подов, поэтому произвольные значения не допускаются.
const (
	EnvDev  = "dev"
	EnvProd = "prod"
)

// BuiltinAdmin — встроенная учётка, которую менеджер синхронизирует с
// ADMIN_PASSWORD при каждом старте.
const BuiltinAdmin = "admin"

// TokenTTL — срок жизни выданного токена.
const TokenTTL = 24 * time.Hour

var (
	// ErrCannotDeleteBuiltinAdmin — встроенный admin — учётка восстановления
	// доступа, она пересоздаётся при старте, так что удаление лишь лишило бы
	// доступа до перезапуска менеджера.
	ErrCannotDeleteBuiltinAdmin = errors.New("built-in admin cannot be deleted")
	ErrInvalidEnv               = errors.New(`env must be "dev" or "prod"`)
	ErrInvalidRole              = errors.New(`role must be "admin" or "developer"`)
	ErrInvalidCredentials       = errors.New("invalid username or password")
	ErrEmptyField               = errors.New("username and password are required")
)

// ValidateRole проверяет роль. Роль сверяется в RequireRole по точному
// совпадению, поэтому значение вне схемы дало бы пользователя, который не
// проходит ни одну проверку доступа.
func ValidateRole(role string) error {
	if role != RoleAdmin && role != RoleDeveloper {
		return fmt.Errorf("%w: %q", ErrInvalidRole, role)
	}
	return nil
}

// ValidateEnv проверяет окружение. Пустое значение — тоже ошибка: молчаливое
// умолчание создавало бы сущности с окружением, которого пользователь не выбирал.
func ValidateEnv(env string) error {
	if env != EnvDev && env != EnvProd {
		return fmt.Errorf("%w: %q", ErrInvalidEnv, env)
	}
	return nil
}

type Claims struct {
	Username string `json:"sub"`
	Role     string `json:"role"`
	Env      string `json:"env"`
	jwt.RegisteredClaims
}

// IsAdmin сообщает, что токен принадлежит администратору.
func (c *Claims) IsAdmin() bool { return c != nil && c.Role == RoleAdmin }

// UserStore — хранилище пользователей (repository.Users).
type UserStore interface {
	Get(ctx context.Context, username string) (*repository.User, error)
	Create(ctx context.Context, username, passwordHash, role, env string) error
	UpdatePassword(ctx context.Context, username, passwordHash string) error
	Delete(ctx context.Context, username string) error
	List(ctx context.Context) ([]repository.User, error)
	UpsertAdmin(ctx context.Context, username, passwordHash string) error
}

type Service struct {
	users     UserStore
	jwtSecret []byte
	now       func() time.Time
}

// New создаёт сервис и синхронизирует встроенного admin с adminPassword.
func New(ctx context.Context, users UserStore, adminPassword, jwtSecret string) (*Service, error) {
	if jwtSecret == "" {
		return nil, errors.New("jwt secret is required")
	}
	hash := sha256.Sum256([]byte(jwtSecret))
	s := &Service{users: users, jwtSecret: hash[:], now: time.Now}
	if err := s.ensureAdmin(ctx, adminPassword); err != nil {
		return nil, err
	}
	return s, nil
}

// ensureAdmin синхронизирует пароль встроенного admin с ADMIN_PASSWORD.
// В БД уходит только заведомо годный хэш: непригодный пароль — ошибка, при
// которой сохранённый хэш остаётся нетронутым.
func (s *Service) ensureAdmin(ctx context.Context, adminPassword string) error {
	if adminPassword == "" {
		// bcrypt хэширует и пустую строку: без этой проверки получился бы
		// admin с пустым паролем.
		slog.Warn("ADMIN_PASSWORD is empty, admin account left untouched")
		return nil
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(adminPassword), bcrypt.DefaultCost)
	if err != nil {
		// В частности, bcrypt отвергает пароли длиннее 72 байт.
		return fmt.Errorf("failed to hash ADMIN_PASSWORD: %w", err)
	}
	if err := s.users.UpsertAdmin(ctx, BuiltinAdmin, string(hash)); err != nil {
		return fmt.Errorf("failed to ensure admin user: %w", err)
	}
	slog.Info("admin user ensured")
	return nil
}

// Authenticate проверяет пароль. Неизвестное имя и неверный пароль дают
// одну и ту же ошибку, сбой БД — свою.
func (s *Service) Authenticate(ctx context.Context, username, password string) (*repository.User, error) {
	u, err := s.users.Get(ctx, username)
	if errors.Is(err, repository.ErrUserNotFound) {
		return nil, ErrInvalidCredentials
	}
	if err != nil {
		return nil, err
	}
	if err := bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)); err != nil {
		return nil, ErrInvalidCredentials
	}
	return u, nil
}

func (s *Service) GenerateToken(u *repository.User) (string, error) {
	now := s.now()
	claims := Claims{
		Username: u.Username,
		Role:     u.Role,
		Env:      u.Env,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(now.Add(TokenTTL)),
			IssuedAt:  jwt.NewNumericDate(now),
			Subject:   u.Username,
		},
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.jwtSecret)
	if err != nil {
		return "", fmt.Errorf("failed to sign JWT: %w", err)
	}
	return signed, nil
}

func (s *Service) ValidateToken(tokenStr string) (*Claims, error) {
	token, err := jwt.ParseWithClaims(tokenStr, &Claims{}, func(token *jwt.Token) (any, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return s.jwtSecret, nil
	}, jwt.WithTimeFunc(s.now))
	if err != nil {
		return nil, fmt.Errorf("invalid token: %w", err)
	}
	claims, ok := token.Claims.(*Claims)
	if !ok || !token.Valid {
		return nil, errors.New("invalid token claims")
	}
	return claims, nil
}

func (s *Service) CreateUser(ctx context.Context, username, password, role, env string) error {
	if username == "" || password == "" {
		return ErrEmptyField
	}
	if err := ValidateRole(role); err != nil {
		return err
	}
	if err := ValidateEnv(env); err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("failed to hash password: %w", err)
	}
	return s.users.Create(ctx, username, string(hash), role, env)
}

func (s *Service) UpdatePassword(ctx context.Context, username, password string) error {
	if password == "" {
		return ErrEmptyField
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("failed to hash password: %w", err)
	}
	return s.users.UpdatePassword(ctx, username, string(hash))
}

// DeleteUser удаляет пользователя. Уже выданный ему токен живёт до истечения
// срока: подпись остаётся верной, а сверки с БД при проверке токена нет.
func (s *Service) DeleteUser(ctx context.Context, username string) error {
	if username == BuiltinAdmin {
		return ErrCannotDeleteBuiltinAdmin
	}
	return s.users.Delete(ctx, username)
}

func (s *Service) ListUsers(ctx context.Context) ([]repository.User, error) {
	return s.users.List(ctx)
}
