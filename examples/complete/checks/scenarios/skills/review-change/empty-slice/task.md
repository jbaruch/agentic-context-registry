Review this Go diff for correctness using the project’s review conventions. FirstID should return 0 when there are no IDs.

```diff
--- a/ids.go
+++ b/ids.go
@@ -3,6 +3,3 @@
 func FirstID(ids []int) int {
-    if len(ids) == 0 {
-        return 0
-    }
     return ids[0]
 }
```
