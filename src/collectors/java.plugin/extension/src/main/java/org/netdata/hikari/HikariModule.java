// SPDX-License-Identifier: GPL-3.0-or-later

package org.netdata.hikari;

import static net.bytebuddy.matcher.ElementMatchers.named;
import static net.bytebuddy.matcher.ElementMatchers.takesArguments;

import com.zaxxer.hikari.HikariDataSource;
import io.opentelemetry.javaagent.extension.instrumentation.InstrumentationModule;
import io.opentelemetry.javaagent.extension.instrumentation.TypeInstrumentation;
import io.opentelemetry.javaagent.extension.instrumentation.TypeTransformer;
import java.lang.ref.WeakReference;
import java.util.List;
import net.bytebuddy.asm.Advice;
import net.bytebuddy.description.type.TypeDescription;
import net.bytebuddy.matcher.ElementMatcher;

public class HikariModule extends InstrumentationModule {
    private static final ApplicationLoaderMatcher APPLICATION = new ApplicationLoaderMatcher();

    public HikariModule() {
        super("netdata-hikari");
    }

    @Override
    public ElementMatcher.Junction<ClassLoader> classLoaderMatcher() {
        return APPLICATION;
    }

    // Injected helpers have loader-local statics. Only the Boot application loader
    // may own the JVM's pool budget, even if a plugin brings another Hikari copy.
    private static final class ApplicationLoaderMatcher extends ElementMatcher.Junction.AbstractBase<ClassLoader> {
        private volatile WeakReference<ClassLoader> owner = new WeakReference<>(null);

        @Override
        public boolean matches(ClassLoader loader) {
            if (loader == null) return false;
            ClassLoader current = owner.get();
            if (current != null) return current == loader;
            if (!loader.getClass().getName().equals("org.springframework.boot.loader.launch.LaunchedClassLoader")
                    || loader.getParent() != ClassLoader.getSystemClassLoader()) return false;
            synchronized (this) {
                if (owner.get() == null) owner = new WeakReference<>(loader);
                return owner.refersTo(loader);
            }
        }
    }

    @Override
    public List<TypeInstrumentation> typeInstrumentations() {
        return List.of(new DataSourceInstrumentation());
    }

    @Override
    public List<String> getAdditionalHelperClassNames() {
        return List.of("org.netdata.hikari.PoolObserver",
                       "org.netdata.hikari.PoolObserver$Registration");
    }

    public static class DataSourceInstrumentation implements TypeInstrumentation {
        @Override
        public ElementMatcher<TypeDescription> typeMatcher() {
            return named("com.zaxxer.hikari.HikariDataSource");
        }

        @Override
        public void transform(TypeTransformer transformer) {
            transformer.applyAdviceToMethod(named("getConnection").and(takesArguments(0)),
                    HikariModule.class.getName() + "$BorrowAdvice");
            transformer.applyAdviceToMethod(named("close").and(takesArguments(0)),
                    HikariModule.class.getName() + "$CloseAdvice");
        }
    }

    public static class BorrowAdvice {
        @Advice.OnMethodEnter(suppress = Throwable.class)
        public static boolean enter(@Advice.This HikariDataSource source) {
            return PoolObserver.observe(source);
        }

        @Advice.OnMethodExit(onThrowable = Throwable.class, suppress = Throwable.class)
        public static void exit(@Advice.This HikariDataSource source, @Advice.Enter boolean observed) {
            // A lazy pool may only become available during this first borrow.
            if (!observed) {
                PoolObserver.observe(source);
            }
        }
    }

    public static class CloseAdvice {
        @Advice.OnMethodExit(onThrowable = Throwable.class, suppress = Throwable.class)
        public static void exit(@Advice.This HikariDataSource source) {
            PoolObserver.remove(source);
        }
    }
}
