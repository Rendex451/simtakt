-- Поля снапшота из v1: имя и описание от пользователя, has_scene — экспорт
-- сцены удался (false — снапшот только с конфигурацией).
ALTER TABLE snapshots
    ADD COLUMN name        TEXT    NOT NULL DEFAULT '',
    ADD COLUMN description TEXT    NOT NULL DEFAULT '',
    ADD COLUMN has_scene   BOOLEAN NOT NULL DEFAULT FALSE;
