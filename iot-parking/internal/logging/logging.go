package logging

import (
	"log"
	"strings"
)
type Logger struct{ level int }
const ( debug=iota; info; warn; errorLvl )
func New(level string)*Logger{
	m:=map[string]int{"debug":debug,"info":info,"warn":warn,"error":errorLvl}
	if v,ok:=m[strings.ToLower(level)]; ok { return &Logger{level:v} }
	return &Logger{level:info}
}
func (l *Logger) Debugf(f string, v ...any){ if l.level<=debug { log.Printf("[DEBUG] "+f,v...) } }
func (l *Logger) Infof(f string, v ...any){ if l.level<=info  { log.Printf("[INFO] "+f,v...) } }
func (l *Logger) Warnf(f string, v ...any){ if l.level<=warn  { log.Printf("[WARN] "+f,v...) } }
func (l *Logger) Errorf(f string, v ...any){ if l.level<=errorLvl { log.Printf("[ERROR] "+f,v...) } }
func (l *Logger) Fatalf(f string, v ...any){ log.Fatalf("[FATAL] "+f,v...) }
