package dao

import "time"

type Dao[E any] interface {
	Insert(entity *E) error
}

type IDbCache interface {
	Add(tableName string, key any, value any, lifeSpan time.Duration)
	Value(key any) (any, bool)
	IsExist(key any) bool
	Clear(tableName string) bool
	Get(key any) (any, bool)
	Set(key any, value any, duration time.Duration)
	Range(f func(key, value any) bool)
	Delete(key any)
	Close()
}
