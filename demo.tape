# Records demo.gif with https://github.com/charmbracelet/vhs
# Needs a database named shop and DATABASE_URL pointing at it.
Output demo.gif
Set FontSize 18
Set Width 1100
Set Height 560
Set Theme "Catppuccin Mocha"
Set TypingSpeed 40ms

Type "pgsnap save before-migration" Enter
Sleep 1.5s
Type `psql -c "DELETE FROM orders WHERE id % 2 = 0"   # oops` Enter
Sleep 1s
Type `psql -tAc "SELECT count(*) FROM orders"` Enter
Sleep 1s
Type "pgsnap restore before-migration" Enter
Sleep 1.5s
Type `psql -tAc "SELECT count(*) FROM orders"` Enter
Sleep 1s
Type "pgsnap list" Enter
Sleep 3s
