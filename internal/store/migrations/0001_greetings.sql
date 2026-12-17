-- +goose Up
CREATE TABLE greetings (
    id INTEGER PRIMARY KEY,
    message TEXT NOT NULL
);
INSERT INTO greetings (id, message) VALUES (1, 'hello world');

-- +goose Down
DROP TABLE greetings;
