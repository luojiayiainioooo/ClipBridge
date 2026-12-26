package com.clipbridge.app.ui

import android.animation.ValueAnimator
import android.annotation.SuppressLint
import android.content.Context
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.LinearGradient
import android.graphics.Paint
import android.graphics.Path
import android.graphics.RadialGradient
import android.graphics.RectF
import android.graphics.Shader
import android.graphics.Typeface
import android.os.SystemClock
import android.view.MotionEvent
import android.view.View
import android.view.animation.OvershootInterpolator
import kotlin.math.abs
import kotlin.math.max
import kotlin.math.min

/**
 * 纯原生可拖动液态玻璃（Liquid Glass）分段滑块：
 * 支持 1:1 跟手拖动、越界橡胶阻尼、速度形变与实时玻璃棱镜曲射光线，亮暗双主题自适应。
 */
class LiquidSegmentedControl(
    context: Context,
    private val labels: List<String>,
    private val keys: List<String>,
    private val onSelected: (String) -> Unit
) : View(context) {

    private var darkMode = false
    private var selectedIndex = 0
    private var hoverIndex = 0

    private var thumbX = 0f
    private var thumbScaleX = 1f
    private var thumbScaleY = 1f
    private var refractShift = 0f
    private var refractTilt = 0f
    private var causticOffset = 0f
    private var lightEnergy = 0f

    private var dragging = false
    private var moved = false
    private var downX = 0f
    private var baseThumbX = 0f
    private var lastX = 0f
    private var lastTime = 0L

    private var snapAnim: ValueAnimator? = null
    private var glowAnim: ValueAnimator? = null

    private val density = resources.displayMetrics.density
    private val padPx = 3.5f * density
    private val trackRect = RectF()
    private val thumbRect = RectF()
    private val clipPath = Path()

    private val trackPaint = Paint(Paint.ANTI_ALIAS_FLAG)
    private val trackBorderPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        style = Paint.Style.STROKE
        strokeWidth = 1f * density
    }
    private val thumbPaint = Paint(Paint.ANTI_ALIAS_FLAG)
    private val thumbRimPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        style = Paint.Style.STROKE
        strokeWidth = 1.2f * density
    }
    private val refractPaint = Paint(Paint.ANTI_ALIAS_FLAG)
    private val causticPaint = Paint(Paint.ANTI_ALIAS_FLAG)
    private val textPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        textAlign = Paint.Align.CENTER
        textSize = 13f * resources.displayMetrics.scaledDensity
    }

    // 缓存绘制阶段 Shader 键，静止重绘时 0 对象分配。
    private var lastShaderSig = 0L
    private var lastStaticShaderDark = false
    private var lastStaticTop = Float.NaN
    private var lastStaticBottom = Float.NaN
    private var lastStaticEnergyBits = -1

    init {
        isClickable = true
        setDarkMode(false)
    }

    fun setDarkMode(dark: Boolean) {
        darkMode = dark
        trackPaint.color = if (dark) Color.argb(38, 255, 255, 255) else Color.argb(34, 120, 120, 128)
        trackBorderPaint.color = if (dark) Color.argb(48, 255, 255, 255) else Color.argb(170, 255, 255, 255)
        invalidate()
    }

    fun setSelectedKey(key: String, animate: Boolean = false) {
        val idx = keys.indexOf(key).coerceAtLeast(0)
        selectedIndex = idx
        hoverIndex = idx
        if (width > 0) {
            val target = slotX(idx)
            if (animate) animateTo(target, idx) else {
                thumbX = target
                lightEnergy = 0f
                invalidate()
            }
        }
    }

    override fun onMeasure(widthMeasureSpec: Int, heightMeasureSpec: Int) {
        val desiredH = (38f * density).toInt()
        val w = MeasureSpec.getSize(widthMeasureSpec)
        val h = resolveSize(desiredH, heightMeasureSpec)
        setMeasuredDimension(w, h)
    }

    override fun onSizeChanged(w: Int, h: Int, oldw: Int, oldh: Int) {
        super.onSizeChanged(w, h, oldw, oldh)
        if (!dragging) {
            thumbX = slotX(selectedIndex)
        }
    }

    private fun slotWidth(): Float = max(1f, (width - padPx * 2f) / labels.size)
    private fun slotX(index: Int): Float = padPx + index * slotWidth()

    override fun onDraw(canvas: Canvas) {
        super.onDraw(canvas)
        if (width <= 0 || height <= 0 || labels.isEmpty()) return

        val h = height.toFloat()
        val r = h / 2f

        // 1. 玻璃凹槽底板
        trackRect.set(0.5f * density, 0.5f * density, width - 0.5f * density, h - 0.5f * density)
        canvas.drawRoundRect(trackRect, r, r, trackPaint)
        canvas.drawRoundRect(trackRect, r, r, trackBorderPaint)

        // 2. 计算液态玻璃滑块几何（含速度拉伸形变）
        val sw = slotWidth()
        val sh = h - padPx * 2f
        val cx = thumbX + sw / 2f
        val cy = h / 2f
        val drawW = sw * thumbScaleX
        val drawH = min(h - 2f * density, sh * thumbScaleY)
        thumbRect.set(cx - drawW / 2f, cy - drawH / 2f, cx + drawW / 2f, cy + drawH / 2f)
        val tr = drawH / 2f

        // 3. 液态玻璃主体渐变 + 顶部折射亮边（仅在几何或主题变化时重建 Shader）
        val energyBits = (lightEnergy * 100f).toInt()
        if (thumbPaint.shader == null || lastStaticShaderDark != darkMode ||
            lastStaticTop != thumbRect.top || lastStaticBottom != thumbRect.bottom || lastStaticEnergyBits != energyBits
        ) {
            lastStaticShaderDark = darkMode
            lastStaticTop = thumbRect.top
            lastStaticBottom = thumbRect.bottom
            lastStaticEnergyBits = energyBits
            thumbPaint.shader = LinearGradient(
                thumbRect.left, thumbRect.top, thumbRect.left, thumbRect.bottom,
                if (darkMode) intArrayOf(
                    Color.argb(92, 255, 255, 255),
                    Color.argb(38, 255, 255, 255),
                    Color.argb(62, 255, 255, 255)
                ) else intArrayOf(
                    Color.argb(235, 255, 255, 255),
                    Color.argb(150, 255, 255, 255),
                    Color.argb(195, 255, 255, 255)
                ),
                floatArrayOf(0f, 0.56f, 1f),
                Shader.TileMode.CLAMP
            )
            thumbRimPaint.shader = LinearGradient(
                thumbRect.left, thumbRect.top, thumbRect.left, thumbRect.bottom,
                if (darkMode) intArrayOf(
                    Color.argb((125 + lightEnergy * 90).toInt().coerceAtMost(255), 255, 255, 255),
                    Color.argb((55 + lightEnergy * 85).toInt().coerceAtMost(255), 100, 190, 255)
                ) else intArrayOf(
                    Color.argb(245, 255, 255, 255),
                    Color.argb((70 + lightEnergy * 90).toInt().coerceAtMost(255), 0, 122, 255)
                ),
                null,
                Shader.TileMode.CLAMP
            )
        }
        canvas.drawRoundRect(thumbRect, tr, tr, thumbPaint)

        // 4. 裁剪滑块内部，渲染拖动实时玻璃棱镜曲射光线 + 弧面焦散
        canvas.save()
        clipPath.reset()
        clipPath.addRoundRect(thumbRect, tr, tr, Path.Direction.CW)
        canvas.clipPath(clipPath)

        val dynSig = (cx.toInt().toLong() shl 32) xor
            (drawW.toInt().toLong() shl 20) xor
            ((refractShift * 100f).toInt().toLong() shl 10) xor
            energyBits.toLong() xor
            (if (darkMode) 1L else 0L)
        if (refractPaint.shader == null || causticPaint.shader == null || dynSig != lastShaderSig) {
            lastShaderSig = dynSig
            val bandShiftPx = refractShift * drawW * 0.45f
            val tiltDx = refractTilt * drawH * 0.03f
            val alphaMain = ((0.26f + lightEnergy * 0.72f) * (if (darkMode) 170 else 235)).toInt().coerceIn(0, 255)
            val alphaTint = ((0.18f + lightEnergy * 0.68f) * (if (darkMode) 140 else 135)).toInt().coerceIn(0, 255)
            refractPaint.shader = LinearGradient(
                thumbRect.left + bandShiftPx - tiltDx, thumbRect.top,
                thumbRect.right + bandShiftPx + tiltDx, thumbRect.bottom,
                intArrayOf(
                    Color.TRANSPARENT,
                    Color.argb(alphaTint, 110, 208, 255),
                    Color.argb(alphaMain, 255, 255, 255),
                    Color.argb(alphaTint, 196, 162, 255),
                    Color.TRANSPARENT
                ),
                floatArrayOf(0.16f, 0.38f, 0.50f, 0.62f, 0.84f),
                Shader.TileMode.CLAMP
            )

            val causticX = cx + causticOffset * drawW * 0.35f
            val causticY = thumbRect.top + drawH * 0.18f
            val causticAlpha = ((0.38f + lightEnergy * 0.58f) * (if (darkMode) 130 else 210)).toInt().coerceIn(0, 255)
            causticPaint.shader = RadialGradient(
                causticX, causticY, max(12f, drawW * 0.55f),
                Color.argb(causticAlpha, 255, 255, 255),
                Color.TRANSPARENT,
                Shader.TileMode.CLAMP
            )
        }
        canvas.drawRect(thumbRect, refractPaint)
        canvas.drawRect(thumbRect, causticPaint)
        canvas.restore()

        // 5. 滑块折射外描边（拖动时发蓝白微光）
        canvas.drawRoundRect(thumbRect, tr, tr, thumbRimPaint)

        // 6. 分段文字
        val fm = textPaint.fontMetrics
        val baseline = cy - (fm.ascent + fm.descent) / 2f
        val activeColor = if (darkMode) Color.parseColor("#F5F5F7") else Color.parseColor("#111114")
        val inactiveColor = if (darkMode) Color.argb(155, 235, 235, 245) else Color.argb(150, 28, 28, 34)
        for (i in labels.indices) {
            val isAct = (i == hoverIndex)
            textPaint.color = if (isAct) activeColor else inactiveColor
            textPaint.typeface = if (isAct) Typeface.DEFAULT_BOLD else Typeface.DEFAULT
            canvas.drawText(labels[i], slotX(i) + sw / 2f, baseline, textPaint)
        }
    }

    @SuppressLint("ClickableViewAccessibility")
    override fun onTouchEvent(event: MotionEvent): Boolean {
        val sw = slotWidth()
        val minTx = padPx
        val maxTx = width - padPx - sw

        when (event.actionMasked) {
            MotionEvent.ACTION_DOWN -> {
                parent?.requestDisallowInterceptTouchEvent(true)
                snapAnim?.cancel()
                glowAnim?.cancel()
                dragging = true
                moved = false
                downX = event.x
                baseThumbX = thumbX
                lastX = event.x
                lastTime = SystemClock.uptimeMillis()
                thumbScaleX = 1.05f
                thumbScaleY = 1.07f
                lightEnergy = 0.55f
                invalidate()
                return true
            }
            MotionEvent.ACTION_MOVE -> {
                if (!dragging) return false
                val dx = event.x - downX
                if (abs(dx) > 4f * density) moved = true
                var rawTx = baseThumbX + dx
                if (rawTx < minTx) rawTx = minTx + (rawTx - minTx) * 0.22f
                else if (rawTx > maxTx) rawTx = maxTx + (rawTx - maxTx) * 0.22f

                val now = SystemClock.uptimeMillis()
                val dt = max(8L, now - lastTime).toFloat()
                val vx = (event.x - lastX) / dt // px/ms
                lastX = event.x
                lastTime = now

                val speed = min(1.8f, abs(vx))
                thumbX = rawTx
                thumbScaleX = 1.04f + speed * 0.13f
                thumbScaleY = 1.06f - speed * 0.05f
                refractTilt = (vx * 18f).coerceIn(-24f, 24f)
                refractShift = (vx * 0.85f).coerceIn(-1f, 1f)
                causticOffset = (vx * 0.75f).coerceIn(-1f, 1f)
                lightEnergy = min(1f, 0.45f + speed * 0.65f)

                val center = thumbX + sw / 2f
                hoverIndex = ((center - padPx) / sw).toInt().coerceIn(0, labels.lastIndex)
                invalidate()
                return true
            }
            MotionEvent.ACTION_UP, MotionEvent.ACTION_CANCEL -> {
                parent?.requestDisallowInterceptTouchEvent(false)
                dragging = false
                val targetIdx = if (!moved) {
                    ((event.x - padPx) / sw).toInt().coerceIn(0, labels.lastIndex)
                } else {
                    hoverIndex
                }
                val changed = targetIdx != selectedIndex
                selectedIndex = targetIdx
                hoverIndex = targetIdx
                animateTo(slotX(targetIdx), targetIdx)
                if (changed) {
                    onSelected(keys[targetIdx])
                }
                return true
            }
        }
        return super.onTouchEvent(event)
    }

    private fun animateTo(targetX: Float, targetIdx: Int) {
        snapAnim?.cancel()
        glowAnim?.cancel()
        val startX = thumbX
        val startSx = thumbScaleX
        val startSy = thumbScaleY
        val startEnergy = max(lightEnergy, 0.82f)
        val dir = if (targetX >= startX) 1f else -1f

        snapAnim = ValueAnimator.ofFloat(0f, 1f).apply {
            duration = 280L
            interpolator = OvershootInterpolator(1.05f)
            addUpdateListener { anim ->
                val p = anim.animatedValue as Float
                thumbX = startX + (targetX - startX) * p
                thumbScaleX = startSx + (1f - startSx) * p.coerceIn(0f, 1f)
                thumbScaleY = startSy + (1f - startSy) * p.coerceIn(0f, 1f)
                refractShift = dir * (1f - p.coerceIn(0f, 1f)) * 0.55f
                refractTilt = dir * (1f - p.coerceIn(0f, 1f)) * 14f
                causticOffset = dir * (1f - p.coerceIn(0f, 1f)) * 0.45f
                invalidate()
            }
            start()
        }
        glowAnim = ValueAnimator.ofFloat(startEnergy, 0f).apply {
            duration = 320L
            addUpdateListener { anim ->
                lightEnergy = anim.animatedValue as Float
                invalidate()
            }
            start()
        }
        hoverIndex = targetIdx
    }
}
