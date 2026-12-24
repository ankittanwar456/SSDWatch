// The macOS warning window. Runs in its own short-lived process
// (`ssdwatch alert-window`), reads the warning as JSON and returns the choice.

#import <Cocoa/Cocoa.h>
#include <sys/resource.h>

enum { kClosed = 0, kRemind = 1, kMute = 2, kQuit = 3, kTimeout = 4 };

static const CGFloat kWidth = 440;
static const CGFloat kInsetX = 22;
static int gResult = kClosed;

// stopModal only takes effect on the next event, so post one.
static void finish(int result) {
	gResult = result;
	[NSApp stopModal];
	[NSApp postEvent:[NSEvent otherEventWithType:NSEventTypeApplicationDefined location:NSZeroPoint
	                               modifierFlags:0 timestamp:0 windowNumber:0 context:nil
	                                     subtype:0 data1:0 data2:0]
	         atStart:YES];
}

@interface SSDPanel : NSPanel
@end
@implementation SSDPanel
- (BOOL)canBecomeKeyWindow { return YES; }
- (void)cancelOperation:(id)sender { [self performClose:sender]; }
@end

@interface SSDFill : NSView
@property(retain) NSColor *color;
@property CGFloat radius;
@end
@implementation SSDFill
- (void)drawRect:(NSRect)dirty {
	[self.color setFill];
	[[NSBezierPath bezierPathWithRoundedRect:self.bounds xRadius:self.radius yRadius:self.radius] fill];
}
@end

// A rounded meter. Past 1.0 the bar stays full, the share over the limit is
// drawn in red, and a tick marks where the limit was.
@interface SSDBar : NSView
@property double fraction;
@property(retain) NSColor *color;
@end
@implementation SSDBar
- (void)drawRect:(NSRect)dirty {
	NSRect b = self.bounds;
	CGFloat r = b.size.height / 2;
	[[NSColor quaternaryLabelColor] setFill];
	[[NSBezierPath bezierPathWithRoundedRect:b xRadius:r yRadius:r] fill];
	double f = self.fraction;
	if (!(f > 0)) return;
	NSRect fill = b;
	fill.size.width = MAX(b.size.height, b.size.width * MIN(f, 1.0));
	[NSGraphicsContext saveGraphicsState];
	[[NSBezierPath bezierPathWithRoundedRect:fill xRadius:r yRadius:r] addClip];
	[self.color setFill];
	NSRectFill(fill);
	if (f > 1.0) {
		CGFloat limitX = floor(b.size.width / f);
		[[NSColor systemRedColor] setFill];
		NSRectFill(NSMakeRect(limitX, 0, b.size.width - limitX, b.size.height));
		[[NSColor labelColor] setFill];
		NSRectFill(NSMakeRect(limitX - 1, 0, 2, b.size.height));
	}
	[NSGraphicsContext restoreGraphicsState];
}
@end

@interface SSDController : NSObject <NSWindowDelegate>
@property(assign) NSPanel *panel;
@end
@implementation SSDController
- (void)choose:(NSButton *)sender { finish((int)sender.tag); }
- (void)timeout:(NSTimer *)timer { finish(kTimeout); }
- (BOOL)windowShouldClose:(NSWindow *)window {
	finish(kClosed);
	return NO;
}
- (void)openActivityMonitor:(id)sender {
	NSWorkspace *ws = [NSWorkspace sharedWorkspace];
	NSURL *url = [ws URLForApplicationWithBundleIdentifier:@"com.apple.ActivityMonitor"];
	if (url) [ws openApplicationAtURL:url configuration:[NSWorkspaceOpenConfiguration configuration] completionHandler:nil];
	// Let Activity Monitor come in front of the warning.
	[self.panel setLevel:NSNormalWindowLevel];
}
@end

static NSString *str(NSDictionary *d, NSString *key) {
	id v = d[key];
	return [v isKindOfClass:[NSString class]] ? v : @"";
}

static double num(NSDictionary *d, NSString *key) {
	id v = d[key];
	return [v isKindOfClass:[NSNumber class]] ? [v doubleValue] : 0;
}

static NSArray *list(NSDictionary *d, NSString *key) {
	id v = d[key];
	return [v isKindOfClass:[NSArray class]] ? v : @[];
}

static NSTextField *label(NSString *text, NSFont *font, NSColor *color) {
	NSTextField *t = [NSTextField labelWithString:text];
	t.font = font;
	t.textColor = color;
	return t;
}

static NSTextField *wrapping(NSString *text, NSFont *font, NSColor *color, CGFloat width) {
	NSTextField *t = [NSTextField wrappingLabelWithString:text];
	t.font = font;
	t.textColor = color;
	t.selectable = NO;
	t.preferredMaxLayoutWidth = width;
	return t;
}

static NSImageView *symbol(NSString *name, CGFloat size, NSFontWeight weight, NSColor *tint) {
	NSImage *img = [NSImage imageWithSystemSymbolName:name accessibilityDescription:nil];
	NSImageView *v = img ? [NSImageView imageViewWithImage:img] : [[[NSImageView alloc] init] autorelease];
	v.symbolConfiguration = [NSImageSymbolConfiguration configurationWithPointSize:size weight:weight];
	v.contentTintColor = tint;
	return v;
}

static NSStackView *stack(NSArray *views, NSUserInterfaceLayoutOrientation o, CGFloat spacing) {
	NSStackView *s = [NSStackView stackViewWithViews:views];
	s.orientation = o;
	s.spacing = spacing;
	s.alignment = o == NSUserInterfaceLayoutOrientationVertical ? NSLayoutAttributeLeading : NSLayoutAttributeCenterY;
	return s;
}

static void pin(NSView *inner, NSView *outer, CGFloat x, CGFloat y) {
	inner.translatesAutoresizingMaskIntoConstraints = NO;
	[outer addSubview:inner];
	[NSLayoutConstraint activateConstraints:@[
		[inner.leadingAnchor constraintEqualToAnchor:outer.leadingAnchor constant:x],
		[inner.trailingAnchor constraintEqualToAnchor:outer.trailingAnchor constant:-x],
		[inner.topAnchor constraintEqualToAnchor:outer.topAnchor constant:y],
		[inner.bottomAnchor constraintEqualToAnchor:outer.bottomAnchor constant:-y],
	]];
}

static void fixSize(NSView *v, CGFloat w, CGFloat h) {
	v.translatesAutoresizingMaskIntoConstraints = NO;
	if (w > 0) [v.widthAnchor constraintEqualToConstant:w].active = YES;
	if (h > 0) [v.heightAnchor constraintEqualToConstant:h].active = YES;
}

static SSDBar *bar(double fraction, NSColor *color, CGFloat width, CGFloat height) {
	SSDBar *b = [[[SSDBar alloc] init] autorelease];
	b.fraction = fraction;
	b.color = color;
	fixSize(b, width, height);
	return b;
}

static NSView *header(NSDictionary *v, NSColor *tone) {
	SSDFill *tile = [[[SSDFill alloc] init] autorelease];
	tile.color = [tone colorWithAlphaComponent:0.16];
	tile.radius = 10;
	fixSize(tile, 44, 44);
	NSImageView *icon = symbol(@"exclamationmark.triangle.fill", 22, NSFontWeightSemibold, tone);
	icon.translatesAutoresizingMaskIntoConstraints = NO;
	[tile addSubview:icon];
	[icon.centerXAnchor constraintEqualToAnchor:tile.centerXAnchor].active = YES;
	[icon.centerYAnchor constraintEqualToAnchor:tile.centerYAnchor constant:-1].active = YES;

	NSTextField *headline = wrapping(str(v, @"headline"), [NSFont systemFontOfSize:16 weight:NSFontWeightBold],
	                                 [NSColor labelColor], kWidth - 56);
	NSStackView *row = stack(@[ tile, headline ], NSUserInterfaceLayoutOrientationHorizontal, 12);
	return row;
}

static NSView *amount(NSDictionary *v, NSColor *tone) {
	NSTextField *big = label(str(v, @"amount"), [NSFont monospacedDigitSystemFontOfSize:30 weight:NSFontWeightSemibold], tone);
	NSTextField *caption = label(str(v, @"caption"), [NSFont systemFontOfSize:13], [NSColor secondaryLabelColor]);
	NSStackView *row = stack(@[ big, caption ], NSUserInterfaceLayoutOrientationHorizontal, 8);
	row.alignment = NSLayoutAttributeFirstBaseline;

	NSMutableArray *parts = [NSMutableArray arrayWithObject:row];
	NSString *limit = str(v, @"limitText");
	if (limit.length) {
		[parts addObject:bar(num(v, @"fraction"), [NSColor systemOrangeColor], kWidth, 8)];
		[parts addObject:label(limit, [NSFont systemFontOfSize:11 weight:NSFontWeightMedium], [NSColor secondaryLabelColor])];
	}
	return stack(parts, NSUserInterfaceLayoutOrientationVertical, 6);
}

static NSView *facts(NSDictionary *v) {
	NSMutableArray *rows = [NSMutableArray array];
	for (id f in list(v, @"facts")) {
		if (![f isKindOfClass:[NSDictionary class]]) continue;
		NSImageView *icon = symbol(str(f, @"symbol"), 13, NSFontWeightRegular, [NSColor secondaryLabelColor]);
		fixSize(icon, 18, 0);
		NSTextField *text = wrapping(str(f, @"text"), [NSFont systemFontOfSize:12], [NSColor labelColor], kWidth - 26);
		NSStackView *row = stack(@[ icon, text ], NSUserInterfaceLayoutOrientationHorizontal, 8);
		row.alignment = NSLayoutAttributeTop;
		[rows addObject:row];
	}
	return rows.count ? stack(rows, NSUserInterfaceLayoutOrientationVertical, 6) : nil;
}

static NSView *listCard(NSDictionary *v, SSDController *controller) {
	const CGFloat inner = kWidth - 28;
	NSTextField *title = label([str(v, @"title") uppercaseString],
	                           [NSFont systemFontOfSize:10 weight:NSFontWeightSemibold], [NSColor secondaryLabelColor]);
	NSButton *monitor = [NSButton buttonWithTitle:@"Open Activity Monitor" target:controller action:@selector(openActivityMonitor:)];
	monitor.bordered = NO;
	monitor.attributedTitle = [[[NSAttributedString alloc]
		initWithString:@"Open Activity Monitor"
		    attributes:@{NSForegroundColorAttributeName : [NSColor linkColor], NSFontAttributeName : [NSFont systemFontOfSize:11]}] autorelease];
	monitor.toolTip = @"Its Disk tab shows what every process has written.";
	NSStackView *top = [[[NSStackView alloc] init] autorelease];
	[top addView:title inGravity:NSStackViewGravityLeading];
	if ([v[@"processes"] isKindOfClass:[NSNumber class]] && [v[@"processes"] boolValue])
		[top addView:monitor inGravity:NSStackViewGravityTrailing];
	fixSize(top, inner, 0);

	NSMutableArray *parts = [NSMutableArray arrayWithObject:top];
	for (id r in list(v, @"rows")) {
		if (![r isKindOfClass:[NSDictionary class]]) continue;
		NSTextField *name = label(str(r, @"name"), [NSFont systemFontOfSize:13 weight:NSFontWeightMedium], [NSColor labelColor]);
		name.lineBreakMode = NSLineBreakByTruncatingTail;
		[name setContentCompressionResistancePriority:NSLayoutPriorityDefaultLow forOrientation:NSLayoutConstraintOrientationHorizontal];
		NSTextField *size = label(str(r, @"amount"), [NSFont monospacedDigitSystemFontOfSize:13 weight:NSFontWeightMedium], [NSColor labelColor]);
		NSStackView *line = [[[NSStackView alloc] init] autorelease];
		[line addView:name inGravity:NSStackViewGravityLeading];
		[line addView:size inGravity:NSStackViewGravityTrailing];
		fixSize(line, inner, 0);

		NSMutableArray *item = [NSMutableArray arrayWithObjects:line, bar(num(r, @"fraction"), [NSColor controlAccentColor], inner, 4), nil];
		NSString *detail = str(r, @"detail");
		if (detail.length) {
			NSTextField *d = label(detail, [NSFont monospacedSystemFontOfSize:10 weight:NSFontWeightRegular], [NSColor tertiaryLabelColor]);
			d.lineBreakMode = NSLineBreakByTruncatingMiddle;
			d.toolTip = detail;
			fixSize(d, inner, 0);
			[item addObject:d];
		}
		[parts addObject:stack(item, NSUserInterfaceLayoutOrientationVertical, 4)];
	}
	NSString *note = str(v, @"note");
	if (note.length) [parts addObject:wrapping(note, [NSFont systemFontOfSize:12], [NSColor secondaryLabelColor], inner)];

	NSStackView *content = stack(parts, NSUserInterfaceLayoutOrientationVertical, 10);
	SSDFill *card = [[[SSDFill alloc] init] autorelease];
	card.color = [[NSColor labelColor] colorWithAlphaComponent:0.05];
	card.radius = 10;
	pin(content, card, 14, 12);
	fixSize(card, kWidth, 0);
	return card;
}

static NSButton *button(NSString *title, int tag, NSString *tip, SSDController *controller) {
	NSButton *b = [NSButton buttonWithTitle:title target:controller action:@selector(choose:)];
	b.tag = tag;
	b.toolTip = tip;
	return b;
}

static NSView *buttons(NSDictionary *v, SSDController *controller) {
	NSStackView *row = [[[NSStackView alloc] init] autorelease];
	row.spacing = 10;
	[row addView:button(@"Mute 24h", kMute, @"No warnings about this for 24 hours.", controller) inGravity:NSStackViewGravityTrailing];
	if ([v[@"canQuit"] isKindOfClass:[NSNumber class]] && [v[@"canQuit"] boolValue]) {
		NSButton *quit = button(@"Quit Processes", kQuit, @"Ends the processes listed above. Unsaved work in them is lost.", controller);
		quit.hasDestructiveAction = YES;
		[row addView:quit inGravity:NSStackViewGravityTrailing];
	}
	NSButton *later = button(@"Remind Me Later", kRemind, @"Warns again if the writing goes on.", controller);
	later.keyEquivalent = @"\r";
	[row addView:later inGravity:NSStackViewGravityTrailing];
	fixSize(row, kWidth, 0);
	return row;
}

static void addMenu(void) {
	NSMenu *mainMenu = [[[NSMenu alloc] init] autorelease];
	NSMenuItem *holder = [[[NSMenuItem alloc] init] autorelease];
	NSMenu *menu = [[[NSMenu alloc] initWithTitle:@"SSD Write Watcher"] autorelease];
	[menu addItemWithTitle:@"Close" action:@selector(performClose:) keyEquivalent:@"w"];
	[menu addItemWithTitle:@"Copy" action:@selector(copy:) keyEquivalent:@"c"];
	holder.submenu = menu;
	[mainMenu addItem:holder];
	NSApp.mainMenu = mainMenu;
}

@interface SSDFlipped : NSView
@end
@implementation SSDFlipped
- (BOOL)isFlipped { return YES; }
@end

// The details scroll when the window would be taller than the screen, so the
// buttons always stay visible.
static NSView *scrolling(NSView *details, CGFloat maxHeight) {
	SSDFlipped *doc = [[[SSDFlipped alloc] init] autorelease];
	pin(details, doc, 0, 0);
	CGFloat height = details.fittingSize.height;
	NSScrollView *scroll = [[[NSScrollView alloc] init] autorelease];
	scroll.drawsBackground = NO;
	scroll.borderType = NSNoBorder;
	scroll.hasVerticalScroller = height > maxHeight;
	scroll.autohidesScrollers = YES;
	scroll.documentView = doc;
	doc.translatesAutoresizingMaskIntoConstraints = NO;
	[NSLayoutConstraint activateConstraints:@[
		[doc.leadingAnchor constraintEqualToAnchor:scroll.contentView.leadingAnchor],
		[doc.topAnchor constraintEqualToAnchor:scroll.contentView.topAnchor],
		[doc.widthAnchor constraintEqualToAnchor:scroll.contentView.widthAnchor],
	]];
	fixSize(scroll, kWidth, MIN(height, maxHeight));
	return scroll;
}

static NSPanel *buildPanel(NSDictionary *v, SSDController *controller) {
	NSColor *tone = num(v, @"fraction") >= 2 ? [NSColor systemRedColor] : [NSColor systemOrangeColor];
	NSMutableArray *details = [NSMutableArray arrayWithObject:amount(v, tone)];
	NSView *f = facts(v);
	if (f) [details addObject:f];
	for (id l in list(v, @"lists"))
		if ([l isKindOfClass:[NSDictionary class]]) [details addObject:listCard(l, controller)];
	NSString *note = str(v, @"note");
	if (note.length) [details addObject:wrapping(note, [NSFont systemFontOfSize:11], [NSColor secondaryLabelColor], kWidth)];
	NSStackView *middle = stack(details, NSUserInterfaceLayoutOrientationVertical, 16);
	fixSize(middle, kWidth, 0);

	SSDPanel *panel = [[SSDPanel alloc] initWithContentRect:NSMakeRect(0, 0, kWidth + 2 * kInsetX, 300)
	                                              styleMask:NSWindowStyleMaskTitled | NSWindowStyleMaskClosable
	                                                backing:NSBackingStoreBuffered
	                                                  defer:NO];
	NSView *top = header(v, tone);
	NSView *bottom = buttons(v, controller);
	const CGFloat insetY = 20, gapTop = 20, gapBottom = 22;
	NSScreen *screen = [NSScreen mainScreen] ?: [NSScreen screens].firstObject;
	CGFloat titlebar = [panel frameRectForContentRect:NSMakeRect(0, 0, 100, 100)].size.height - 100;
	CGFloat maxHeight = screen.visibleFrame.size.height - titlebar - 2 * insetY - gapTop - gapBottom -
	                    top.fittingSize.height - bottom.fittingSize.height - 40;

	NSView *scroll = scrolling(middle, MAX(maxHeight, 120));
	NSStackView *root = stack(@[ top, scroll, bottom ], NSUserInterfaceLayoutOrientationVertical, gapTop);
	[root setCustomSpacing:gapBottom afterView:scroll];
	NSView *content = [[[NSView alloc] init] autorelease];
	pin(root, content, kInsetX, insetY);

	panel.title = str(v, @"title");
	panel.contentView = content;
	panel.delegate = controller;
	panel.level = NSFloatingWindowLevel;
	panel.hidesOnDeactivate = NO;
	panel.releasedWhenClosed = NO;
	panel.collectionBehavior = NSWindowCollectionBehaviorCanJoinAllSpaces | NSWindowCollectionBehaviorFullScreenAuxiliary;
	[content layoutSubtreeIfNeeded];
	[panel setContentSize:content.fittingSize];
	controller.panel = panel;
	return panel;
}

int ssd_alert_window(const char *json, int len) {
	@autoreleasepool {
		NSData *data = [NSData dataWithBytes:json length:len];
		NSDictionary *v = [NSJSONSerialization JSONObjectWithData:data options:0 error:nil];
		if (![v isKindOfClass:[NSDictionary class]]) return -1;

		// The watcher runs as a background, low-priority job; a window it opens should not.
		setpriority(PRIO_DARWIN_PROCESS, 0, 0);

		[NSApplication sharedApplication];
		[NSApp setActivationPolicy:NSApplicationActivationPolicyAccessory];
		[NSApp finishLaunching];
		addMenu();

		SSDController *controller = [[[SSDController alloc] init] autorelease];
		NSPanel *panel = buildPanel(v, controller);
		[panel center];
		CGFloat shift = 26 * MIN(num(v, @"slot"), 6);
		NSRect frame = NSOffsetRect(panel.frame, shift, -shift);
		NSRect screen = (panel.screen ?: [NSScreen mainScreen]).visibleFrame;
		frame.origin.x = MAX(NSMinX(screen), MIN(frame.origin.x, NSMaxX(screen) - frame.size.width));
		frame.origin.y = MAX(NSMinY(screen), MIN(frame.origin.y, NSMaxY(screen) - frame.size.height));
		[panel setFrameOrigin:frame.origin];

		[NSApp activateIgnoringOtherApps:YES];
		[panel makeKeyAndOrderFront:nil];
		NSTimer *timer = [NSTimer timerWithTimeInterval:1800 target:controller selector:@selector(timeout:) userInfo:nil repeats:NO];
		[[NSRunLoop currentRunLoop] addTimer:timer forMode:NSModalPanelRunLoopMode];
		[NSApp runModalForWindow:panel];
		[timer invalidate];
		panel.delegate = nil;
		[panel orderOut:nil];
		return gResult;
	}
}
