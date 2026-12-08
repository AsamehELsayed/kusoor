# ٠٦ — الاختبارات

## اختبارات المحرك (من غير قاعدة بيانات)
| Test | بيتأكد من إيه |
|---|---|
| TestDeckExample | أرقام منى وسارة من العرض |
| TestAllocateExamples | أمثلة التوزيع، ومنها إن التعادل للأقدم |
| TestCostHalfEvenMatchesReference | التقريب البنكي مطابق لحساب كسور مضبوط، على آلاف الأرقام العشوائية |
| TestAllocateProperties | محدش بياخد أكتر من طلبه، والمجموع مظبوط |
| TestSettleConservesEverything | في دفعات عشوائية وسمسار بيغلط، كل وحدة وكل قرش ليهم مكان |
| TestHouseKeepsOnlyAFractionWithoutDrift | من غير تغير في السعر، البيت مابياخدش أكتر من جزء من سهم |
| TestNoOverflowNearLimits | الأرقام الضخمة بتوقف البرنامج بدل ما تحسب غلط |

اختبارات الخصائص بتولد مدخلات عشوائية كتير. لو لقت مشكلة، بتصغر المثال لأبسط شكل وبتحفظه علشان تكرره.

## اختبارات على قاعدة بيانات حقيقية
| Test | بيتأكد من إيه |
|---|---|
| TestConcurrentReservations | ألف طلب في نفس اللحظة على رصيد يكفي ٦٠٠: بالظبط ٦٠٠ بينجحوا |
| TestPlaceOrderIsIdempotent | نفس المفتاح مرتين: طلب واحد وحجز واحد |
| TestJournalIsAppendOnlyAndBalanced | التعديل والمسح مرفوضين، والقيد اللي مش متوازن مرفوض |
| TestBatchEndToEnd | دفعة كاملة من الطلب للتسوية |
| TestTwoWorkersNeverShareAnOrder | أربع عمال في نفس الوقت، وكل طلب في دفعة واحدة بس |
| TestChaos | تمان دورات بسمسار بيغلط بكل الطرق، والثوابت بتتفحص بعد كل دورة |

## التشغيل
```powershell
docker compose up -d --wait
goose up
$env:DATABASE_URL = "postgres://kusoor:kusoor_dev@localhost:5432/kusoor?sslmode=disable"
go test ./...
```
- فاحص التسابق محتاج مترجم سي، ومش موجود على جهازك. الاختبار الآلي على جيت هب بيشغله.
